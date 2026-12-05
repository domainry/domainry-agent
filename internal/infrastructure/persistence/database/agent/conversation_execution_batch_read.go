package agent

import (
	"context"
	"fmt"
	"sort"

	sdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-orm/query"
)

type frozenExecutionStepBatchRecord struct {
	physical           conversationStepRecord
	header             executionStepHeader
	input              sdk.ConversationStepRequest
	lineageDigest      string
	authorizationEpoch string
	inputStatus        string
	invalidatedCode    string
	inputRevision      int64
}

// readFrozenExecutionSteps performs a fixed four-stage read regardless of the
// number of steps: headers, inputs, deduplicated catalogs and source edges.
// The loops below only assemble and validate already-loaded rows.
func (s *ConversationStore) readFrozenExecutionSteps(ctx context.Context, db conversationDB, claim persistence.ConversationClaim, predicate query.Predicate) ([]persistence.ConversationExecutionStep, error) {
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationRunStepTable).
		Columns(conversationStepRecordColumns...).Where(predicate).
		OrderBy(query.Ascending("step_no")).Limit(257).Build()
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, err
	}
	records := make(map[int]*frozenExecutionStepBatchRecord)
	order := make([]int, 0, 256)
	for rows.Next() {
		if len(order) == 256 {
			return nil, errorsJoinClose(conversationError("unavailable", "source_limit_exceeded"), rows)
		}
		physical, header, scanErr := scanConversationStepRecord(rows)
		if scanErr != nil {
			return nil, errorsJoinClose(scanErr, rows)
		}
		if physical.ownerKey != conversationOwner(claim.Authority) || physical.conversationID != claim.Run.ConversationID || physical.runID != claim.Run.ID || physical.step < 0 {
			return nil, errorsJoinClose(conversationError("conflict", "step_projection_drift"), rows)
		}
		if _, duplicate := records[physical.step]; duplicate {
			return nil, errorsJoinClose(conversationError("conflict", "step_projection_drift"), rows)
		}
		records[physical.step] = &frozenExecutionStepBatchRecord{physical: physical, header: header}
		order = append(order, physical.step)
	}
	if err = closeConversationRows(rows); err != nil {
		return nil, fmt.Errorf("finish frozen Conversation step headers: %w", err)
	}

	statement, args, err = query.NewSelectBuilder(s.store.Renderer(), conversationStepInputTable).
		Columns("step_no", "input_revision", "input_status", "lineage_digest", "authorization_epoch", "invalidated_code", "tools_hash", "payload_json").
		Where(predicate).OrderBy(query.Ascending("step_no")).Limit(257).Build()
	if err != nil {
		return nil, err
	}
	rows, err = db.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, err
	}
	catalogHashes := map[string]struct{}{}
	seenInputs := make(map[int]bool, len(records))
	for rows.Next() {
		var number int
		var inputRevision int64
		var inputStatus, lineageDigest, authorizationEpoch, invalidatedCode, toolsHash string
		var raw []byte
		if err = rows.Scan(&number, &inputRevision, &inputStatus, &lineageDigest, &authorizationEpoch, &invalidatedCode, &toolsHash, &raw); err != nil {
			return nil, errorsJoinClose(err, rows)
		}
		record, found := records[number]
		if !found || seenInputs[number] || inputRevision != conversationContextInputRevision || !validConversationAuthorizationEpoch(authorizationEpoch) ||
			inputStatus != "frozen" && inputStatus != "invalidated" || inputStatus == "frozen" && invalidatedCode != "" || inputStatus == "invalidated" && invalidatedCode == "" || toolsHash != record.header.ToolsHash {
			return nil, errorsJoinClose(conversationError("conflict", "input_projection_drift"), rows)
		}
		if inputStatus == "invalidated" {
			return nil, errorsJoinClose(conversationError("conflict", "input_invalidated"), rows)
		}
		if err = unmarshalDurableJSON(raw, &record.input); err != nil {
			return nil, errorsJoinClose(fmt.Errorf("decode frozen Conversation step %d input: %w", number, err), rows)
		}
		record.inputRevision, record.inputStatus = inputRevision, inputStatus
		record.lineageDigest, record.authorizationEpoch, record.invalidatedCode = lineageDigest, authorizationEpoch, invalidatedCode
		seenInputs[number] = true
		catalogHashes[toolsHash] = struct{}{}
	}
	if err = closeConversationRows(rows); err != nil {
		return nil, fmt.Errorf("finish frozen Conversation step inputs: %w", err)
	}
	if len(seenInputs) != len(records) {
		return nil, conversationError("conflict", "step_input_conflict")
	}

	catalogs := make(map[string][]sdk.ConversationToolDefinition, len(catalogHashes))
	if len(catalogHashes) > 0 {
		statement, args, err = query.NewSelectBuilder(s.store.Renderer(), conversationToolCatalogTable).
			Columns("catalog_hash", "payload_json").Where(query.And(
			query.Equal("owner_key", conversationOwner(claim.Authority)), query.Equal("conversation_id", claim.Run.ConversationID),
			query.In("catalog_hash", orderedAdmissionValues(catalogHashes)...),
		)).Build()
		if err != nil {
			return nil, err
		}
		rows, err = db.QueryContext(ctx, statement, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var hash string
			var raw []byte
			if err = rows.Scan(&hash, &raw); err != nil {
				return nil, errorsJoinClose(err, rows)
			}
			if !artifactSHA(hash) || executionJSONHash(raw) != hash {
				return nil, errorsJoinClose(conversationError("conflict", "tool_catalog_changed"), rows)
			}
			var tools []sdk.ConversationToolDefinition
			if err = unmarshalDurableJSON(raw, &tools); err != nil {
				return nil, errorsJoinClose(fmt.Errorf("decode frozen Conversation Tool catalog %q: %w", hash, err), rows)
			}
			if _, duplicate := catalogs[hash]; duplicate {
				return nil, errorsJoinClose(conversationError("conflict", "tool_catalog_changed"), rows)
			}
			catalogs[hash] = tools
		}
		if err = closeConversationRows(rows); err != nil {
			return nil, fmt.Errorf("finish frozen Conversation Tool catalogs: %w", err)
		}
		if len(catalogs) != len(catalogHashes) {
			return nil, conversationError("conflict", "tool_catalog_changed")
		}
	}

	edges, err := s.readStepSourceEdges(ctx, db, predicate)
	if err != nil {
		return nil, err
	}
	edgesByStep := make(map[int][]sdk.ConversationRunReference, len(edges))
	for _, edge := range edges {
		if _, found := records[edge.Step]; !found {
			return nil, conversationError("conflict", "source_reference_invalid")
		}
		edgesByStep[edge.Step] = append([]sdk.ConversationRunReference(nil), edge.Sources...)
	}

	sort.Ints(order)
	out := make([]persistence.ConversationExecutionStep, 0, len(order))
	for _, number := range order {
		record := records[number]
		// Tools is not omitempty in the frozen protocol. Preserve an admitted
		// empty catalog as [] instead of collapsing it to nil/null, otherwise
		// the exact recovered request no longer matches its durable hash.
		catalog := catalogs[record.header.ToolsHash]
		if catalog == nil {
			record.input.Tools = nil
		} else {
			record.input.Tools = make([]sdk.ConversationToolDefinition, len(catalog))
			copy(record.input.Tools, catalog)
		}
		record.input.ContextSources = append([]sdk.ConversationRunReference(nil), edgesByStep[number]...)
		lineage, lineageErr := completeConversationStepContextLineage(claim, number, record.input)
		if lineageErr != nil {
			return nil, lineageErr
		}
		actualLineageDigest, lineageErr := conversationContextLineageDigest(lineage)
		if lineageErr != nil {
			return nil, lineageErr
		}
		if actualLineageDigest != record.lineageDigest {
			return nil, conversationError("conflict", "input_lineage_drift")
		}
		actualInputHash, hashErr := frozenExecutionInputHash(record.input)
		if hashErr != nil {
			return nil, hashErr
		}
		if actualInputHash != record.header.InputHash {
			return nil, conversationError("conflict", "step_input_conflict")
		}
		out = append(out, persistence.ConversationExecutionStep{
			Number: number, Input: record.input, Result: record.header.Result,
			CreatedAt: record.header.CreatedAt, UpdatedAt: record.header.UpdatedAt,
		})
	}
	return out, nil
}

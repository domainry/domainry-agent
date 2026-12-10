package agent

import (
	"context"
	"database/sql"
	"fmt"
	"sort"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	agentpersistence "github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-agent/internal/dataaccess"
	agentharness "github.com/domainry/domainry-agent/internal/harness"
	agentdriver "github.com/domainry/domainry-agent/internal/infrastructure/persistence/driver"
	"github.com/domainry/domainry-orm/query"
)

const (
	conversationContextInputRevision = int64(1)
	conversationContextBatchLimit    = 256
	conversationContextFragmentLimit = 512
	conversationContextParentLimit   = 4096
	conversationContextParentChunk   = 2048
)

type conversationContextLineageRecord struct {
	messageNo       int
	providerVisible bool
	fragment        agentharness.ContextFragment
	raw             []byte
}

func collectConversationContextLineage(count int, message func(int) (string, string)) ([]conversationContextLineageRecord, error) {
	records := make([]conversationContextLineageRecord, 0, count)
	fragments := make([]agentharness.ContextFragment, 0, count)
	parentEdges := 0
	for index := 0; index < count; index++ {
		role, content := message(index)
		var (
			fragment agentharness.ContextFragment
			err      error
		)
		switch role {
		case agentharness.ContextDataRole:
			fragment, err = agentharness.DecodeContextDataFragment([]byte(content))
		case agentharness.ContextControlRole:
			fragment, err = agentharness.DecodeContextPolicyFragment([]byte(content))
		default:
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("decode context lineage message %d: %w", index, err)
		}
		raw, err := marshalDurableJSON(fragment)
		if err != nil {
			return nil, fmt.Errorf("encode context lineage message %d: %w", index, err)
		}
		parentEdges += len(fragment.Parents())
		if len(records) == conversationContextFragmentLimit || parentEdges > conversationContextParentLimit {
			return nil, conversationError("bad_request", "context_lineage_limit_exceeded")
		}
		records = append(records, conversationContextLineageRecord{messageNo: index, providerVisible: true, fragment: fragment, raw: raw})
		fragments = append(fragments, fragment)
	}
	if len(records) == 0 {
		return nil, nil
	}
	if _, err := agentharness.NewContextBundle(fragments); err != nil {
		return nil, fmt.Errorf("compile model-input context lineage: %w", err)
	}
	return records, nil
}

func collectConversationModelContextLineage(messages []agentsdk.ConversationModelMessage) ([]conversationContextLineageRecord, error) {
	return collectConversationContextLineage(len(messages), func(index int) (string, string) {
		return messages[index].Role, messages[index].Content
	})
}

func collectConversationStepContextLineage(messages []agentsdk.ConversationStepMessage) ([]conversationContextLineageRecord, error) {
	return collectConversationContextLineage(len(messages), func(index int) (string, string) {
		return messages[index].Role, messages[index].Content
	})
}

func completeConversationInputLineage(
	claim agentpersistence.ConversationClaim,
	step int,
	count int,
	explicit []conversationContextLineageRecord,
	message func(int) (string, any),
	sources []agentsdk.ConversationRunReference,
) ([]conversationContextLineageRecord, error) {
	if step < -1 || step >= 256 {
		return nil, conversationError("bad_request", "context_lineage_invalid")
	}
	scopeDigest, err := agentharness.ContextScopeDigest(claim.Authority.RuntimeID, claim.Authority.TenantID, claim.Authority.UserID, claim.Run.ConversationID)
	if err != nil {
		return nil, fmt.Errorf("compile input lineage scope: %w", err)
	}
	byMessage := make(map[int]conversationContextLineageRecord, len(explicit))
	for _, record := range explicit {
		if !record.providerVisible || record.messageNo < 0 || record.messageNo >= count {
			return nil, conversationError("bad_request", "context_lineage_invalid")
		}
		if _, duplicate := byMessage[record.messageNo]; duplicate {
			return nil, conversationError("bad_request", "context_lineage_invalid")
		}
		byMessage[record.messageNo] = record
	}
	records := make([]conversationContextLineageRecord, 0, count+len(sources)+8)
	fragments := make([]agentharness.ContextFragment, 0, count+len(sources)+8)
	appendFragment := func(messageNo int, visible bool, fragment agentharness.ContextFragment) error {
		raw, encodeErr := marshalDurableJSON(fragment)
		if encodeErr != nil {
			return fmt.Errorf("encode completed input lineage fragment: %w", encodeErr)
		}
		if len(records) >= conversationContextFragmentLimit {
			return conversationError("bad_request", "context_lineage_limit_exceeded")
		}
		records = append(records, conversationContextLineageRecord{messageNo: messageNo, providerVisible: visible, fragment: fragment, raw: raw})
		fragments = append(fragments, fragment)
		return nil
	}
	for index := 0; index < count; index++ {
		if record, ok := byMessage[index]; ok {
			records = append(records, record)
			fragments = append(fragments, record.fragment)
			continue
		}
		role, value := message(index)
		raw, encodeErr := marshalDurableJSON(value)
		if encodeErr != nil {
			return nil, fmt.Errorf("encode input lineage message %d: %w", index, encodeErr)
		}
		messageDigest := agentharness.NewDigest(raw)
		kind, trust, origin := agentharness.ContextKindData, agentharness.ContextTrustUntrustedData, agentharness.ContextOriginExternalData
		switch role {
		case "system":
			kind, trust, origin = agentharness.ContextKindPolicy, agentharness.ContextTrustPolicyInstruction, agentharness.ContextOriginCodePolicy
		case "user":
			kind, origin = agentharness.ContextKindInput, agentharness.ContextOriginPrincipalInput
		case "assistant":
			kind, origin = agentharness.ContextKindDerived, agentharness.ContextOriginDerivedData
		case "tool":
			origin = agentharness.ContextOriginToolOutput
		default:
			return nil, conversationError("bad_request", "context_lineage_message_invalid")
		}
		identity := agentharness.NewDigest([]byte(fmt.Sprintf("%s\x00%d\x00%d\x00%s", claim.Run.ID, step, index, messageDigest)))
		fragment, freezeErr := agentharness.FreezeContextFragment(agentharness.ContextFragmentSpec{
			ID: agentharness.FragmentID("model-message-" + string(identity)[:32]), Kind: kind, Trust: trust, ScopeDigest: scopeDigest,
			Origin: agentharness.ContextOrigin{Class: origin, Locator: fmt.Sprintf("model-input-message:%s:%d:%d", claim.Run.ID, step, index), Revision: string(messageDigest), Digest: messageDigest},
		}, map[string]any{"message_digest": string(messageDigest), "role": role})
		if freezeErr != nil {
			return nil, fmt.Errorf("freeze input lineage message %d: %w", index, freezeErr)
		}
		if err = appendFragment(index, true, fragment); err != nil {
			return nil, err
		}
	}
	seenSources := make(map[agentsdk.ConversationRunReference]struct{}, len(sources))
	for _, source := range sources {
		if _, duplicate := seenSources[source]; duplicate {
			continue
		}
		seenSources[source] = struct{}{}
		raw, encodeErr := marshalDurableJSON(source)
		if encodeErr != nil {
			return nil, fmt.Errorf("encode input lineage source: %w", encodeErr)
		}
		sourceDigest := agentharness.NewDigest(raw)
		identity := agentharness.NewDigest([]byte("source\x00" + string(sourceDigest)))
		fragment, freezeErr := agentharness.FreezeContextFragment(agentharness.ContextFragmentSpec{
			ID: agentharness.FragmentID("source-reference-" + string(identity)[:32]), Kind: agentharness.ContextKindReference, Trust: agentharness.ContextTrustOpaqueReference, ScopeDigest: scopeDigest,
			Origin: agentharness.ContextOrigin{Class: agentharness.ContextOriginOpaqueReference, Locator: "conversation-run:" + source.ConversationID + ":" + source.RunID, Revision: fmt.Sprintf("before-%d", source.BeforeStep), Digest: sourceDigest},
		}, map[string]any{"reference_digest": string(sourceDigest)})
		if freezeErr != nil {
			return nil, fmt.Errorf("freeze input lineage source: %w", freezeErr)
		}
		if err = appendFragment(-1, false, fragment); err != nil {
			return nil, err
		}
	}
	parents := append([]agentharness.ContextFragment(nil), fragments...)
	for level := 0; len(parents) > 0; level++ {
		next := make([]agentharness.ContextFragment, 0, (len(parents)+255)/256)
		for offset := 0; offset < len(parents); offset += 256 {
			end := min(offset+256, len(parents))
			group := parents[offset:end]
			parentDigests := make([]string, len(group))
			for index, parent := range group {
				parentDigests[index] = string(parent.Digest())
			}
			digestRaw, encodeErr := marshalDurableJSON(parentDigests)
			if encodeErr != nil {
				return nil, fmt.Errorf("encode input lineage parent digest: %w", encodeErr)
			}
			groupDigest := agentharness.NewDigest(digestRaw)
			identity := agentharness.NewDigest([]byte(fmt.Sprintf("assembly\x00%s\x00%d\x00%d\x00%s", claim.Run.ID, step, level, groupDigest)))
			fragment, deriveErr := agentharness.DeriveContextFragment(agentharness.ContextFragmentSpec{
				ID: agentharness.FragmentID("input-assembly-" + string(identity)[:32]), Kind: agentharness.ContextKindDerived, Trust: agentharness.ContextTrustUntrustedData, ScopeDigest: scopeDigest,
				Origin: agentharness.ContextOrigin{Class: agentharness.ContextOriginDerivedData, Locator: fmt.Sprintf("input-assembly:%s:%d:%d:%d", claim.Run.ID, step, level, offset/256), Revision: string(groupDigest), Digest: groupDigest},
			}, map[string]any{"parent_digest": string(groupDigest), "parent_count": len(group)}, group)
			if deriveErr != nil {
				return nil, fmt.Errorf("derive input lineage assembly: %w", deriveErr)
			}
			if err = appendFragment(-1, false, fragment); err != nil {
				return nil, err
			}
			next = append(next, fragment)
		}
		if len(next) == 1 {
			break
		}
		parents = next
	}
	if len(records) > 0 {
		all := make([]agentharness.ContextFragment, len(records))
		for index, record := range records {
			all[index] = record.fragment
		}
		if _, err = agentharness.NewContextBundle(all); err != nil {
			return nil, fmt.Errorf("compile completed input lineage: %w", err)
		}
	}
	return records, nil
}

func completeConversationModelContextLineage(claim agentpersistence.ConversationClaim, messages []agentsdk.ConversationModelMessage, sources []agentsdk.ConversationRunReference) ([]conversationContextLineageRecord, error) {
	explicit, err := collectConversationModelContextLineage(messages)
	if err != nil {
		return nil, err
	}
	return completeConversationInputLineage(claim, -1, len(messages), explicit, func(index int) (string, any) {
		return messages[index].Role, messages[index]
	}, sources)
}

func completeConversationStepContextLineage(claim agentpersistence.ConversationClaim, step int, input agentsdk.ConversationStepRequest) ([]conversationContextLineageRecord, error) {
	explicit, err := collectConversationStepContextLineage(input.Messages)
	if err != nil {
		return nil, err
	}
	return completeConversationInputLineage(claim, step, len(input.Messages), explicit, func(index int) (string, any) {
		return input.Messages[index].Role, input.Messages[index]
	}, input.ContextSources)
}

func conversationContextLineageDigest(records []conversationContextLineageRecord) (string, error) {
	if len(records) == 0 {
		return "", nil
	}
	fragments := make([]agentharness.ContextFragment, len(records))
	for index, record := range records {
		fragments[index] = record.fragment
	}
	bundle, err := agentharness.NewContextBundle(fragments)
	if err != nil {
		return "", fmt.Errorf("compile context lineage digest: %w", err)
	}
	return string(bundle.Digest()), nil
}

func (s *ConversationStore) writeContextLineage(ctx context.Context, tx *sql.Tx, claim agentpersistence.ConversationClaim, step int, inputRevision int64, records []conversationContextLineageRecord) error {
	fragments, parents, err := conversationContextLineageInserts(claim, step, inputRevision, records)
	if err != nil {
		return err
	}
	inserts := append([]agentdriver.AtomicRowsInsert{fragments}, parents...)
	for index, insert := range inserts {
		if len(insert.Rows) == 0 {
			continue
		}
		builder := query.NewInsertBuilder(s.store.Renderer(), insert.Table).Columns(insert.Columns...)
		for _, row := range insert.Rows {
			builder.Values(row...)
		}
		statement, args, buildErr := builder.Build()
		if buildErr = conversationExec(ctx, tx, statement, args, buildErr); buildErr != nil {
			if index == 0 {
				return fmt.Errorf("insert context fragments: %w", buildErr)
			}
			return fmt.Errorf("insert context fragment parents: %w", buildErr)
		}
	}
	return nil
}

func conversationContextLineageInserts(claim agentpersistence.ConversationClaim, step int, inputRevision int64, records []conversationContextLineageRecord) (agentdriver.AtomicRowsInsert, []agentdriver.AtomicRowsInsert, error) {
	if len(records) == 0 {
		return agentdriver.AtomicRowsInsert{}, nil, nil
	}
	if inputRevision < 1 || len(records) > conversationContextFragmentLimit {
		return agentdriver.AtomicRowsInsert{}, nil, conversationError("bad_request", "context_lineage_invalid")
	}
	owner := conversationOwner(claim.Authority)
	fragments := agentdriver.AtomicRowsInsert{Table: conversationContextFragmentTable, Columns: []string{
		"owner_key", "conversation_id", "run_id", "step_no", "input_revision", "fragment_no", "message_no", "provider_visible",
		"fragment_id", "fragment_kind", "trust_class", "origin_class", "origin_locator", "origin_locator_digest",
		"source_revision", "source_digest", "scope_digest", "expires_at", "payload_digest", "lineage_digest", "fragment_digest", "fragment_json",
	}, Rows: make([][]any, 0, len(records))}
	type parentRow struct {
		fragmentNo int
		parentNo   int
		parent     agentharness.ContextParent
	}
	parentRows := make([]parentRow, 0)
	for fragmentNo, record := range records {
		fragment := record.fragment
		origin := fragment.Origin()
		fragments.Rows = append(fragments.Rows, []any{
			owner, claim.Run.ConversationID, claim.Run.ID, step, inputRevision, fragmentNo, record.messageNo, record.providerVisible,
			string(fragment.ID()), string(fragment.Kind()), string(fragment.Trust()), string(origin.Class), origin.Locator,
			string(agentharness.NewDigest([]byte(origin.Locator))), origin.Revision, string(origin.Digest), string(fragment.ScopeDigest()),
			fragment.ExpiresAt(), string(fragment.Payload().Digest()), string(fragment.LineageDigest()), string(fragment.Digest()), record.raw,
		})
		for parentNo, parent := range fragment.Parents() {
			parentRows = append(parentRows, parentRow{fragmentNo: fragmentNo, parentNo: parentNo, parent: parent})
		}
	}
	parentInserts := make([]agentdriver.AtomicRowsInsert, 0, (len(parentRows)+conversationContextParentChunk-1)/conversationContextParentChunk)
	for offset := 0; offset < len(parentRows); offset += conversationContextParentChunk {
		end := min(offset+conversationContextParentChunk, len(parentRows))
		parents := agentdriver.AtomicRowsInsert{Table: conversationContextParentTable, Columns: []string{
			"owner_key", "conversation_id", "run_id", "step_no", "input_revision", "fragment_no", "parent_no", "parent_id", "parent_digest", "parent_trust",
		}, Rows: make([][]any, 0, end-offset)}
		for _, row := range parentRows[offset:end] {
			parents.Rows = append(parents.Rows, []any{owner, claim.Run.ConversationID, claim.Run.ID, step, inputRevision, row.fragmentNo, row.parentNo, string(row.parent.ID), string(row.parent.Digest), string(row.parent.Trust)})
		}
		parentInserts = append(parentInserts, parents)
	}
	return fragments, parentInserts, nil
}

type conversationContextScope struct {
	owner, conversationID, runID string
	step                         int
	revision                     int64
}

func contextLineageScope(value dataaccess.ConversationContextLineageQuery) (conversationContextScope, error) {
	if err := conversationAuthority(value.Authority); err != nil {
		return conversationContextScope{}, err
	}
	if !personalMemoryKey(value.ConversationID) || !personalMemoryKey(value.RunID) || value.Step < -1 || value.Step >= 256 || value.InputRevision < 1 {
		return conversationContextScope{}, conversationError("bad_request", "context_lineage_query_invalid")
	}
	return conversationContextScope{
		owner: conversationOwner(value.Authority), conversationID: value.ConversationID, runID: value.RunID,
		step: value.Step, revision: value.InputRevision,
	}, nil
}

func contextLineagePredicate(scope conversationContextScope) query.Predicate {
	return query.And(
		query.Equal("owner_key", scope.owner), query.Equal("conversation_id", scope.conversationID), query.Equal("run_id", scope.runID),
		query.Equal("step_no", scope.step), query.Equal("input_revision", scope.revision),
	)
}

type loadedContextFragment struct {
	fragmentNo      int
	messageNo       int
	providerVisible bool
	fragment        agentharness.ContextFragment
}

func (s *ConversationStore) ConversationContextLineages(ctx context.Context, queries []dataaccess.ConversationContextLineageQuery) ([]dataaccess.ConversationContextLineageResult, error) {
	return s.conversationContextLineages(ctx, s.store.Database(), queries)
}

func (s *ConversationStore) conversationContextLineages(ctx context.Context, db conversationDB, values []dataaccess.ConversationContextLineageQuery) ([]dataaccess.ConversationContextLineageResult, error) {
	if len(values) > conversationContextBatchLimit {
		return nil, conversationError("bad_request", "context_lineage_batch_limit_exceeded")
	}
	results := make([]dataaccess.ConversationContextLineageResult, len(values))
	positions := make(map[conversationContextScope][]int, len(values))
	for index, value := range values {
		results[index].Query = value
		scope, err := contextLineageScope(value)
		if err != nil {
			results[index].Err = err
			continue
		}
		positions[scope] = append(positions[scope], index)
	}
	if len(positions) == 0 {
		return results, nil
	}
	scopes := make([]conversationContextScope, 0, len(positions))
	predicates := make([]query.Predicate, 0, len(positions))
	for scope := range positions {
		scopes = append(scopes, scope)
	}
	sort.Slice(scopes, func(i, j int) bool {
		left, right := scopes[i], scopes[j]
		if left.owner != right.owner {
			return left.owner < right.owner
		}
		if left.conversationID != right.conversationID {
			return left.conversationID < right.conversationID
		}
		if left.runID != right.runID {
			return left.runID < right.runID
		}
		if left.step != right.step {
			return left.step < right.step
		}
		return left.revision < right.revision
	})
	for _, scope := range scopes {
		predicates = append(predicates, contextLineagePredicate(scope))
	}
	fragmentsByScope, fragmentErrors, err := s.readContextFragments(ctx, db, query.Or(predicates...), len(scopes)*(conversationContextFragmentLimit+1))
	if err != nil {
		return nil, err
	}
	parentsByFragment, parentErrors, err := s.readContextParents(ctx, db, query.Or(predicates...), len(scopes)*(conversationContextParentLimit+1))
	if err != nil {
		return nil, err
	}
	for _, scope := range scopes {
		loaded := fragmentsByScope[scope]
		itemErr := fragmentErrors[scope]
		if itemErr == nil {
			itemErr = parentErrors[scope]
		}
		if len(loaded) > conversationContextFragmentLimit {
			itemErr = conversationError("conflict", "context_lineage_limit_exceeded")
		}
		fragments := make([]agentharness.ContextFragment, len(loaded))
		messageIndexes := make([]int, len(loaded))
		lastVisibleMessage := -1
		for index, item := range loaded {
			if itemErr != nil {
				break
			}
			if item.fragmentNo != index || item.providerVisible && (item.messageNo < 0 || item.messageNo <= lastVisibleMessage) || !item.providerVisible && item.messageNo != -1 {
				itemErr = conversationError("conflict", "context_lineage_invalid")
				break
			}
			if item.providerVisible {
				lastVisibleMessage = item.messageNo
			}
			expectedParents := item.fragment.Parents()
			actualParents := parentsByFragment[contextParentScope{conversationContextScope: scope, fragmentNo: item.fragmentNo}]
			if len(actualParents) != len(expectedParents) {
				itemErr = conversationError("conflict", "context_lineage_invalid")
				break
			}
			for parentNo := range expectedParents {
				if actualParents[parentNo] != expectedParents[parentNo] {
					itemErr = conversationError("conflict", "context_lineage_invalid")
					break
				}
			}
			fragments[index], messageIndexes[index] = item.fragment, item.messageNo
		}
		if itemErr == nil {
			for parentScope := range parentsByFragment {
				if parentScope.conversationContextScope == scope && (parentScope.fragmentNo < 0 || parentScope.fragmentNo >= len(loaded)) {
					itemErr = conversationError("conflict", "context_lineage_invalid")
					break
				}
			}
		}
		var bundle *agentharness.ContextBundle
		if itemErr == nil && len(fragments) > 0 {
			value, bundleErr := agentharness.NewContextBundle(fragments)
			if bundleErr != nil {
				itemErr = fmt.Errorf("restore context lineage bundle: %w", bundleErr)
			} else {
				bundle = &value
			}
		}
		for _, resultIndex := range positions[scope] {
			results[resultIndex].Bundle = bundle
			results[resultIndex].MessageIndexes = append([]int(nil), messageIndexes...)
			results[resultIndex].Err = itemErr
		}
	}
	return results, nil
}

func (s *ConversationStore) readContextFragments(ctx context.Context, db conversationDB, predicate query.Predicate, limit int) (map[conversationContextScope][]loadedContextFragment, map[conversationContextScope]error, error) {
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationContextFragmentTable).Columns(
		"owner_key", "conversation_id", "run_id", "step_no", "input_revision", "fragment_no", "message_no", "provider_visible",
		"fragment_id", "fragment_kind", "trust_class", "origin_class", "origin_locator", "origin_locator_digest",
		"source_revision", "source_digest", "scope_digest", "expires_at", "payload_digest", "lineage_digest", "fragment_digest", "fragment_json",
	).Where(predicate).OrderBy(
		query.Ascending("owner_key"), query.Ascending("conversation_id"), query.Ascending("run_id"), query.Ascending("step_no"), query.Ascending("input_revision"), query.Ascending("fragment_no"),
	).Limit(limit).Build()
	if err != nil {
		return nil, nil, err
	}
	rows, err := db.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, nil, err
	}
	out := make(map[conversationContextScope][]loadedContextFragment)
	itemErrors := make(map[conversationContextScope]error)
	read := 0
	for rows.Next() {
		read++
		var (
			scope                                                        conversationContextScope
			fragmentNo, messageNo                                        int
			providerVisible                                              bool
			fragmentID, kind, trust, originClass, locator, locatorDigest string
			sourceRevision, sourceDigest, scopeDigest, payloadDigest     string
			lineageDigest, fragmentDigest                                string
			expiresAt                                                    int64
			raw                                                          []byte
		)
		if err = rows.Scan(
			&scope.owner, &scope.conversationID, &scope.runID, &scope.step, &scope.revision, &fragmentNo, &messageNo, &providerVisible,
			&fragmentID, &kind, &trust, &originClass, &locator, &locatorDigest, &sourceRevision, &sourceDigest, &scopeDigest,
			&expiresAt, &payloadDigest, &lineageDigest, &fragmentDigest, &raw,
		); err != nil {
			return nil, nil, errorsJoinClose(err, rows)
		}
		var fragment agentharness.ContextFragment
		if err = unmarshalDurableJSON(raw, &fragment); err != nil {
			itemErrors[scope] = fmt.Errorf("decode stored context fragment: %w", err)
			continue
		}
		origin := fragment.Origin()
		if fragmentID != string(fragment.ID()) || kind != string(fragment.Kind()) || trust != string(fragment.Trust()) ||
			originClass != string(origin.Class) || locator != origin.Locator || locatorDigest != string(agentharness.NewDigest([]byte(origin.Locator))) ||
			sourceRevision != origin.Revision || sourceDigest != string(origin.Digest) || scopeDigest != string(fragment.ScopeDigest()) || expiresAt != fragment.ExpiresAt() ||
			payloadDigest != string(fragment.Payload().Digest()) || lineageDigest != string(fragment.LineageDigest()) || fragmentDigest != string(fragment.Digest()) {
			itemErrors[scope] = conversationError("conflict", "context_lineage_projection_drift")
			continue
		}
		out[scope] = append(out[scope], loadedContextFragment{fragmentNo: fragmentNo, messageNo: messageNo, providerVisible: providerVisible, fragment: fragment})
	}
	if err = rows.Err(); err != nil {
		return nil, nil, errorsJoinClose(err, rows)
	}
	if read == limit {
		return nil, nil, errorsJoinClose(conversationError("conflict", "context_lineage_limit_exceeded"), rows)
	}
	return out, itemErrors, rows.Close()
}

type contextParentScope struct {
	conversationContextScope
	fragmentNo int
}

func (s *ConversationStore) readContextParents(ctx context.Context, db conversationDB, predicate query.Predicate, limit int) (map[contextParentScope][]agentharness.ContextParent, map[conversationContextScope]error, error) {
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationContextParentTable).Columns(
		"owner_key", "conversation_id", "run_id", "step_no", "input_revision", "fragment_no", "parent_no", "parent_id", "parent_digest", "parent_trust",
	).Where(predicate).OrderBy(
		query.Ascending("owner_key"), query.Ascending("conversation_id"), query.Ascending("run_id"), query.Ascending("step_no"), query.Ascending("input_revision"), query.Ascending("fragment_no"), query.Ascending("parent_no"),
	).Limit(limit).Build()
	if err != nil {
		return nil, nil, err
	}
	rows, err := db.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, nil, err
	}
	out := make(map[contextParentScope][]agentharness.ContextParent)
	itemErrors := make(map[conversationContextScope]error)
	read := 0
	for rows.Next() {
		read++
		var (
			scope                   conversationContextScope
			fragmentNo, parentNo    int
			parentID, digest, trust string
		)
		if err = rows.Scan(&scope.owner, &scope.conversationID, &scope.runID, &scope.step, &scope.revision, &fragmentNo, &parentNo, &parentID, &digest, &trust); err != nil {
			return nil, nil, errorsJoinClose(err, rows)
		}
		key := contextParentScope{conversationContextScope: scope, fragmentNo: fragmentNo}
		if parentNo != len(out[key]) || parentNo >= 256 {
			itemErrors[scope] = conversationError("conflict", "context_lineage_invalid")
			continue
		}
		out[key] = append(out[key], agentharness.ContextParent{ID: agentharness.FragmentID(parentID), Digest: agentharness.Digest(digest), Trust: agentharness.ContextTrust(trust)})
	}
	if err = rows.Err(); err != nil {
		return nil, nil, errorsJoinClose(err, rows)
	}
	if read == limit {
		return nil, nil, errorsJoinClose(conversationError("conflict", "context_lineage_limit_exceeded"), rows)
	}
	return out, itemErrors, rows.Close()
}

var _ dataaccess.ConversationContextLineageBatchReader = (*ConversationStore)(nil)

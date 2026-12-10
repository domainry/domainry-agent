package application

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/artifact"
	"github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-agent/internal/dataaccess"
)

type artifactPageBatchRepository struct {
	persistence.ConversationRepository
	persistence.ConversationArtifactRepository
	artifactItems, versionItems         []agentsdk.ConversationArtifact
	records                             map[dataaccess.ConversationArtifactRecordQuery]persistence.ConversationArtifactRecord
	batchErr                            error
	batchCalls, batchItems, singleReads int
}

func (r *artifactPageBatchRepository) Artifacts(context.Context, agentsdk.ConversationArtifactQuery, agentsdk.ConversationAuthority) (agentsdk.ConversationArtifactPage, error) {
	return agentsdk.ConversationArtifactPage{Items: append([]agentsdk.ConversationArtifact(nil), r.artifactItems...), Complete: true}, nil
}

func (r *artifactPageBatchRepository) ArtifactVersions(context.Context, string, int64, int, agentsdk.ConversationAuthority) (agentsdk.ConversationArtifactVersions, error) {
	return agentsdk.ConversationArtifactVersions{Items: append([]agentsdk.ConversationArtifact(nil), r.versionItems...), Complete: true}, nil
}

func (r *artifactPageBatchRepository) ArtifactRecord(context.Context, string, int64, agentsdk.ConversationAuthority) (persistence.ConversationArtifactRecord, error) {
	r.singleReads++
	return persistence.ConversationArtifactRecord{}, errors.New("single ArtifactRecord read must not be used")
}

func (r *artifactPageBatchRepository) ConversationArtifactRecords(_ context.Context, queries []dataaccess.ConversationArtifactRecordQuery, _ agentsdk.ConversationAuthority) ([]dataaccess.ConversationArtifactRecordResult, error) {
	r.batchCalls++
	r.batchItems += len(queries)
	if r.batchErr != nil {
		return nil, r.batchErr
	}
	results := make([]dataaccess.ConversationArtifactRecordResult, len(queries))
	for index, query := range queries {
		results[index] = dataaccess.ConversationArtifactRecordResult{Query: query, Record: r.records[query]}
	}
	return results, nil
}

type artifactPageGrantPolicy struct{}

func (artifactPageGrantPolicy) AuthorizeConversationTool(context.Context, agentsdk.ConversationToolRequest) (agentsdk.ConversationToolAuthorization, error) {
	return agentsdk.ConversationToolAuthorization{Granted: true}, nil
}

func TestArtifactToolSchemasKeepAuthorityAndStorageHostOwned(t *testing.T) {
	catalog, err := compileConversationTools(standardConversationToolProtocolRegistry(), agentsdk.ArtifactConversationTools())
	if err != nil {
		t.Fatal(err)
	}
	for _, sample := range []struct {
		tool, input string
		valid       bool
	}{
		{"artifact_create", `{"title":"周报","content":{"kind":"markdown","markdown":"本周进度"}}`, true},
		{"artifact_create", `{"title":"费用","content":{"kind":"table","table":{"columns":[{"key":"value","label":"金额","type":"number"}],"rows":[["9007199254740993.01"],[null]]}}}`, true},
		{"artifact_create", `{"title":"费用","content":{"kind":"table","table":{"columns":[{"key":"value","label":"金额","type":"number"}],"rows":[[9007199254740993.01]]}}}`, false},
		{"artifact_create", `{"title":"周报","content":{"kind":"markdown","markdown":"x"},"source_run_id":"run"}`, false},
		{"artifact_create", `{"title":"周报","content":{"kind":"markdown","markdown":"x"},"sources":{"version":1,"runs":[]}}`, false},
		{"artifact_create", `{"title":"周报","content":{"kind":"markdown","markdown":"x"},"body_ref":"content_fake"}`, false},
		{"artifact_edit", `{"id":"art_123","expected_version":2,"patch":{"text":[{"find":"第二节","replace":"新第二节"}]}}`, true},
		{"artifact_edit", `{"id":"art_123","expected_version":2,"patch":{"owner_user_id":"other"}}`, false},
		{"artifact_read", `{"id":"art_123","version":2,"offset":0,"max_bytes":1024}`, true},
		{"artifact_read", `{"id":"art_123","authority":{"user_id":"other"}}`, false},
		{"artifact_export", `{"id":"art_123","version":1,"format":"csv"}`, true},
		{"artifact_export", `{"id":"art_123","version":0,"format":"markdown"}`, false},
		{"artifact_export", `{"id":"art_123","version":1,"format":"csv","path":"/tmp/file"}`, false},
	} {
		err := catalog[sample.tool].validateInput([]byte(sample.input), 1<<20)
		if (err == nil) != sample.valid {
			t.Errorf("%s valid=%v: %s: %v", sample.tool, sample.valid, sample.input, err)
		}
	}
}

func TestArtifactReadPagesPreserveUTF8AndExplicitWideTableProjection(t *testing.T) {
	value := agentsdk.ConversationArtifactVersion{Content: agentsdk.ConversationArtifactContent{Kind: "markdown", Markdown: strings.Repeat("汉", 100)}}
	first, err := artifactReadPage(value, agentsdk.ConversationArtifactRead{MaxBytes: 256})
	if err != nil || first.NextOffset != 255 || first.Complete {
		t.Fatal("UTF-8 page boundary failed", err)
	}
	second, err := artifactReadPage(value, agentsdk.ConversationArtifactRead{Offset: first.NextOffset, MaxBytes: 256})
	if err != nil || !second.Complete || first.Markdown+second.Markdown != value.Content.Markdown {
		t.Fatal("Markdown pagination lost data", err)
	}
	if _, err = artifactReadPage(value, agentsdk.ConversationArtifactRead{Offset: 1}); err == nil {
		t.Fatal("mid-rune offset accepted")
	}
	table := &agentsdk.ConversationArtifactTable{Rows: [][]*string{{}}}
	for i := 0; i < 50; i++ {
		key := fmt.Sprintf("column%d", i)
		table.Columns = append(table.Columns, agentsdk.ConversationArtifactColumn{Key: key, Label: key, Type: "text"})
		text := strings.Repeat("x", 14000)
		table.Rows[0] = append(table.Rows[0], &text)
	}
	value.Content = agentsdk.ConversationArtifactContent{Kind: "table", Table: table}
	if _, _, err = artifact.Encode(value.Content); err != nil {
		t.Fatal("fixture must be a valid stored artifact", err)
	}
	wide, err := artifactReadPage(value, agentsdk.ConversationArtifactRead{})
	if err != nil || !wide.RowTooLarge || wide.Complete || wide.NextOffset != 0 || len(wide.Table.Rows) != 0 || len(wide.Table.Columns) != 50 {
		t.Fatal("wide row was truncated or falsely marked complete", err)
	}
	selected, err := artifactReadPage(value, agentsdk.ConversationArtifactRead{Columns: []string{"column0", "column1"}})
	if err != nil || !selected.Complete || !selected.Projected || len(selected.Table.Rows) != 1 || len(selected.Table.Rows[0]) != 2 || *selected.Table.Rows[0][0] != *table.Rows[0][0] {
		t.Fatal("explicit column projection lost exact values", err)
	}
	if len(value.Content.Table.Columns) != 50 || len(value.Content.Table.Rows[0]) != 50 {
		t.Fatal("paging mutated the saved content")
	}
}

func TestArtifactPagesLoadImmutableRecordsInOneBatch(t *testing.T) {
	authority := agentsdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "user"}
	repository := &artifactPageBatchRepository{records: map[dataaccess.ConversationArtifactRecordQuery]persistence.ConversationArtifactRecord{}}
	for index := 1; index <= 50; index++ {
		artifactItem := agentsdk.ConversationArtifact{ID: fmt.Sprintf("artifact-%03d", index), Version: 1, Title: fmt.Sprintf("Artifact %d", index)}
		repository.artifactItems = append(repository.artifactItems, artifactItem)
		artifactQuery := dataaccess.ConversationArtifactRecordQuery{ArtifactID: artifactItem.ID, Version: artifactItem.Version}
		repository.records[artifactQuery] = persistence.ConversationArtifactRecord{Artifact: artifactItem, Sources: &agentsdk.ConversationSources{Version: 1}}

		versionItem := agentsdk.ConversationArtifact{ID: "artifact-versions", Version: int64(index), Title: fmt.Sprintf("Version %d", index)}
		repository.versionItems = append(repository.versionItems, versionItem)
		versionQuery := dataaccess.ConversationArtifactRecordQuery{ArtifactID: versionItem.ID, Version: versionItem.Version}
		repository.records[versionQuery] = persistence.ConversationArtifactRecord{Artifact: versionItem, Sources: &agentsdk.ConversationSources{Version: 1}}
	}
	sourceScopes := 0
	service := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{runtimeID: authority.RuntimeID,
		repo: repository,
		options: ConversationOptions{
			PersonalAuthorizer: artifactPageGrantPolicy{},
			BeginSourceAuthorizationScope: func(ctx context.Context) (context.Context, func() error) {
				sourceScopes++
				return ctx, func() error { return nil }
			},
		}},
	})
	page, err := service.Artifacts(t.Context(), agentsdk.ConversationArtifactQuery{Limit: 50}, authority)
	if err != nil || len(page.Items) != 50 {
		t.Fatalf("Artifact page items=%d err=%v", len(page.Items), err)
	}
	versions, err := service.ArtifactVersions(t.Context(), "artifact-versions", 0, 50, authority)
	if err != nil || len(versions.Items) != 50 {
		t.Fatalf("Artifact versions=%d err=%v", len(versions.Items), err)
	}
	if repository.batchCalls != 2 || repository.batchItems != 100 || repository.singleReads != 0 || sourceScopes != 2 {
		t.Fatalf("batch_calls=%d batch_items=%d single_reads=%d source_scopes=%d", repository.batchCalls, repository.batchItems, repository.singleReads, sourceScopes)
	}
}

func TestArtifactRecordBatchPreservesReaderFailureCause(t *testing.T) {
	want := errors.New("database unavailable")
	repository := &artifactPageBatchRepository{batchErr: want}
	_, err := newConversationArtifactRecordBatch(repository, agentsdk.ConversationAuthority{}).Load(t.Context(), []dataaccess.ConversationArtifactRecordQuery{{ArtifactID: "artifact-one", Version: 1}})
	if !errors.Is(err, want) || !strings.Contains(err.Error(), "read conversation Artifact record batch") {
		t.Fatalf("batch failure error=%v", err)
	}
}

package application

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	sdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	agentharness "github.com/domainry/domainry-agent/internal/harness"
)

type contextSourceTestRepository struct {
	persistence.ConversationRepository
	input      string
	references []sdk.ConversationReference
	snapshot   *persistence.ConversationSourceSnapshot
}

func (r *contextSourceTestRepository) History(_ context.Context, id string, after, through int64, limit int, _ sdk.ConversationAuthority) ([]sdk.ConversationMessage, error) {
	if id != "conversation" || after != 6 || through != 7 || limit != 1 {
		return nil, errors.New("unexpected context source history scope")
	}
	return []sdk.ConversationMessage{{ConversationID: id, Seq: 7, Role: "user", Content: r.input, References: r.references}}, nil
}

type contextSourceTestSelector struct {
	*contextSourceTestValue
	include bool
}

func (s *contextSourceTestSelector) IncludeConversationContext(sdk.ConversationContextSourceRequest) bool {
	return s.include
}

func (r *contextSourceTestRepository) ConversationSourceSnapshot(_ context.Context, ref sdk.ConversationRunReference, authority sdk.ConversationAuthority) (persistence.ConversationSourceSnapshot, error) {
	if r.snapshot == nil || ref.ConversationID != r.snapshot.Run.ConversationID || ref.RunID != r.snapshot.Run.ID || ref.BeforeStep != 0 || authority != r.snapshot.Authority {
		return persistence.ConversationSourceSnapshot{}, errors.New("unexpected registered context source snapshot scope")
	}
	return *r.snapshot, nil
}

type contextSourceTestValue struct {
	definition       sdk.ConversationContextSourceDefinition
	content          sdk.ConversationContextSourceContent
	reads            int
	authorizes       int
	singleReads      int
	singleAuthorizes int
	revoked          error
}

type contextSourceTestBatcher struct {
	sources          map[string]*contextSourceTestValue
	readBatches      int
	authorizeBatches int
	readCallErr      error
	authorizeCallErr error
}

func (batcher *contextSourceTestBatcher) ReadConversationContexts(_ context.Context, request sdk.ConversationContextSourceRequest, keys []string) ([]ConversationContextSourceBatchContent, []error, error) {
	batcher.readBatches++
	results := make([]ConversationContextSourceBatchContent, len(keys))
	itemErrors := make([]error, len(keys))
	for index, key := range keys {
		source := batcher.sources[key]
		if source == nil {
			itemErrors[index] = errors.New("source missing from batch")
			results[index].Key = key
			continue
		}
		if request.CurrentInput != "use the corrected quarter" || request.ConversationID != "conversation" || request.RunID != "run" {
			itemErrors[index] = errors.New("source received the wrong task input")
			results[index].Key = key
			continue
		}
		source.reads++
		results[index] = ConversationContextSourceBatchContent{Key: key, Content: source.content}
	}
	return results, itemErrors, batcher.readCallErr
}

func (batcher *contextSourceTestBatcher) AuthorizeConversationContexts(_ context.Context, request sdk.ConversationContextSourceRequest, references []sdk.ConversationContextSourceReference) ([]string, []error, error) {
	batcher.authorizeBatches++
	keys := make([]string, len(references))
	itemErrors := make([]error, len(references))
	for index, reference := range references {
		keys[index] = reference.Key
		source := batcher.sources[reference.Key]
		if source == nil || request.CurrentInput != "use the corrected quarter" || reference.DefinitionHash != mustConversationDigest(source.definition) {
			itemErrors[index] = errors.New("source authorization was not bound to the frozen value")
			continue
		}
		source.authorizes++
		itemErrors[index] = source.revoked
	}
	return keys, itemErrors, batcher.authorizeCallErr
}

func (s *contextSourceTestValue) ConversationContextSourceDefinition() sdk.ConversationContextSourceDefinition {
	return s.definition
}

func (s *contextSourceTestValue) ReadConversationContext(_ context.Context, request sdk.ConversationContextSourceRequest) (sdk.ConversationContextSourceContent, error) {
	if request.CurrentInput != "use the corrected quarter" || request.ConversationID != "conversation" || request.RunID != "run" {
		return sdk.ConversationContextSourceContent{}, errors.New("source received the wrong task input")
	}
	s.reads++
	s.singleReads++
	return s.content, nil
}

func (s *contextSourceTestValue) AuthorizeConversationContext(_ context.Context, request sdk.ConversationContextSourceRequest, reference sdk.ConversationContextSourceReference) error {
	if request.CurrentInput != "use the corrected quarter" || reference.Key != s.definition.Key || reference.DefinitionHash != mustConversationDigest(s.definition) {
		return errors.New("source authorization was not bound to the frozen value")
	}
	s.authorizes++
	s.singleAuthorizes++
	return s.revoked
}

func contextSourceDefinition(key, kind, refresh, trust string, order int, stable bool) sdk.ConversationContextSourceDefinition {
	return sdk.ConversationContextSourceDefinition{Key: key, Kind: kind, Scope: sdk.ConversationContextScopeTask, Refresh: refresh, Trust: trust, Order: order, MaxBytes: 1024, StablePrefix: stable}
}

func contextSourceMessageTestRequest(scope string) sdk.ConversationContextSourceRequest {
	request := sdk.ConversationContextSourceRequest{Authority: sdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "user"}, ConversationID: "conversation", RunID: "run", Purpose: "reply"}
	if scope == sdk.ConversationContextScopeTask {
		request.TaskID = "task"
	}
	return request
}

func decodeContextFragmentPayload(t *testing.T, message string) (agentharness.ContextFragment, conversationContextFragmentPayload) {
	t.Helper()
	var fragment agentharness.ContextFragment
	if err := json.Unmarshal([]byte(message), &fragment); err != nil {
		t.Fatalf("decode context fragment: %v", err)
	}
	var payload conversationContextFragmentPayload
	if err := json.Unmarshal(fragment.Payload().Payload(), &payload); err != nil {
		t.Fatalf("decode context fragment payload: %v", err)
	}
	return fragment, payload
}

func TestConversationContextSourceMessageEmbedsJSONWithoutDoubleEncoding(t *testing.T) {
	definition := contextSourceDefinition(interactiveConversationRequestSourceKey, sdk.ConversationContextKindHostData, sdk.ConversationContextRefreshRun, sdk.ConversationContextTrustData, 0, false)
	jsonContent := `{"route_candidates":[{"route_type":"proposal","target_key":"quota.topup"}]}`
	message, err := conversationContextSourceMessage(definition, sdk.ConversationContextSourceContent{Version: "v1", Content: jsonContent, UpdatedAt: time.Unix(1, 0).UTC()}, contextSourceMessageTestRequest(definition.Scope))
	if err != nil || strings.Contains(message, `\"route_candidates\"`) {
		t.Fatalf("JSON source was double encoded: %q", message)
	}
	fragment, envelope := decodeContextFragmentPayload(t, message)
	content, ok := envelope.Content.(map[string]any)
	if !ok || content["route_candidates"] == nil || fragment.Trust() != agentharness.ContextTrustUntrustedData {
		t.Fatalf("JSON source envelope content=%#v trust=%s", envelope.Content, fragment.Trust())
	}

	genericDefinition := contextSourceDefinition("current", sdk.ConversationContextKindHostData, sdk.ConversationContextRefreshRun, sdk.ConversationContextTrustData, 0, false)
	textMessage, err := conversationContextSourceMessage(genericDefinition, sdk.ConversationContextSourceContent{Version: "v2", Content: `{"quarter":"Q3"}`, UpdatedAt: time.Unix(1, 0).UTC()}, contextSourceMessageTestRequest(genericDefinition.Scope))
	_, textEnvelope := decodeContextFragmentPayload(t, textMessage)
	if err != nil || textEnvelope.Content != `{"quarter":"Q3"}` {
		t.Fatalf("generic source content was reinterpreted: %q", textMessage)
	}
}

func TestConversationContextSourceRegistryRejectsAmbiguousTrustAndFreezesOrder(t *testing.T) {
	stable := &contextSourceTestValue{definition: contextSourceDefinition("project", sdk.ConversationContextKindProjectInstructions, sdk.ConversationContextRefreshRun, sdk.ConversationContextTrustInstruction, 100, true)}
	dynamic := &contextSourceTestValue{definition: contextSourceDefinition("record", sdk.ConversationContextKindBusinessRecord, sdk.ConversationContextRefreshStep, sdk.ConversationContextTrustData, -100, false)}
	options := ConversationOptions{ContextBytes: 8192, ContextSources: []sdk.ConversationContextSource{dynamic, stable}, ContextSourceBatcher: &contextSourceTestBatcher{}}
	if err := prepareConversationContextSources(&options); err != nil || options.ContextSources[0].ConversationContextSourceDefinition() != stable.definition || options.ContextSources[1].ConversationContextSourceDefinition() != dynamic.definition {
		t.Fatal("stable source prefix and deterministic order were not frozen", err)
	}

	cases := []ConversationOptions{
		{ContextBytes: 8192, ContextSources: []sdk.ConversationContextSource{&contextSourceTestValue{definition: contextSourceDefinition("record", sdk.ConversationContextKindBusinessRecord, sdk.ConversationContextRefreshRun, sdk.ConversationContextTrustInstruction, 0, false)}}},
		{ContextBytes: 8192, ContextSources: []sdk.ConversationContextSource{&contextSourceTestValue{definition: contextSourceDefinition("file", sdk.ConversationContextKindFileReference, sdk.ConversationContextRefreshRun, sdk.ConversationContextTrustData, 0, false)}}},
		{ContextBytes: 8192, ContextSources: []sdk.ConversationContextSource{&contextSourceTestValue{definition: contextSourceDefinition("project", sdk.ConversationContextKindProjectInstructions, sdk.ConversationContextRefreshStep, sdk.ConversationContextTrustInstruction, 0, true)}}},
		{ContextBytes: 8192, ContextSources: []sdk.ConversationContextSource{stable, stable}},
		{ContextBytes: 4096, ContextSources: []sdk.ConversationContextSource{stable, dynamic, &contextSourceTestValue{definition: contextSourceDefinition("large", sdk.ConversationContextKindHostData, sdk.ConversationContextRefreshRun, sdk.ConversationContextTrustData, 0, false)}}},
	}
	for index := range cases {
		if err := prepareConversationContextSources(&cases[index]); err == nil {
			t.Fatalf("invalid source registry case %d was accepted", index)
		}
	}
}

func TestConversationContextWindowMeasuresRunsWithoutRegisteredSources(t *testing.T) {
	input := sdk.ConversationModelRequest{Messages: []sdk.ConversationModelMessage{{Role: "system", Content: "stable instructions"}, {Role: "user", Content: "current request"}}}
	if err := finalizeConversationModelContext(&input, 4096); err != nil {
		t.Fatal(err)
	}
	want, err := conversationContextSize(input.Messages)
	if err != nil {
		t.Fatal(err)
	}
	if input.Context != nil || input.ContextWindow == nil || input.ContextWindow.InputBytes != want || input.ContextWindow.LimitBytes != 4096 || input.ContextWindow.PressurePermille != want*1000/4096 || input.ContextWindow.ProviderSerialized {
		t.Fatal("ordinary unregistered context pressure was not measured", input.ContextWindow)
	}
}

func TestConversationReferencesAreFrozenAndReachOnlySelectedContextSources(t *testing.T) {
	frozen, err := freezeConversationReferences([]sdk.ConversationReference{{Kind: "product.record", Payload: []byte(`{ "record_id": "one", "count": 2 }`)}})
	if err != nil || len(frozen) != 1 || string(frozen[0].Payload) != `{"count":2,"record_id":"one"}` {
		t.Fatalf("references were not canonically frozen: %#v %v", frozen, err)
	}
	if _, err = freezeConversationReferences([]sdk.ConversationReference{{Kind: "product.record", Payload: []byte(`["not-an-object"]`)}}); err == nil {
		t.Fatal("non-object reference payload was accepted")
	}

	base := &contextSourceTestValue{definition: sdk.ConversationContextSourceDefinition{
		Key: "selected", Kind: sdk.ConversationContextKindHostData, Scope: sdk.ConversationContextScopeConversation,
		Refresh: sdk.ConversationContextRefreshRun, Trust: sdk.ConversationContextTrustData, MaxBytes: 1024,
	}}
	selected := &contextSourceTestSelector{contextSourceTestValue: base, include: true}
	skipped := &contextSourceTestSelector{contextSourceTestValue: &contextSourceTestValue{definition: sdk.ConversationContextSourceDefinition{
		Key: "skipped", Kind: sdk.ConversationContextKindHostData, Scope: sdk.ConversationContextScopeConversation,
		Refresh: sdk.ConversationContextRefreshRun, Trust: sdk.ConversationContextTrustData, MaxBytes: 1024,
	}}, include: false}
	options := ConversationOptions{ContextBytes: 8192, ContextSources: []sdk.ConversationContextSource{skipped, selected}, ContextSourceBatcher: &contextSourceTestBatcher{}}
	if err = prepareConversationContextSources(&options); err != nil {
		t.Fatal(err)
	}
	repo := &contextSourceTestRepository{input: "current request", references: frozen}
	service := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{repo: repo, options: options}})
	claim := persistence.ConversationClaim{Authority: sdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "user"}, Run: sdk.ConversationRun{ID: "run", ConversationID: "conversation", UserSeq: 7}}
	request, err := service.conversationContextSourceRequest(t.Context(), claim, "reply", 0)
	if err != nil || len(request.References) != 1 || string(request.References[0].Payload) != string(frozen[0].Payload) {
		t.Fatalf("frozen references did not reach context source request: %#v %v", request.References, err)
	}
	request.References[0].Payload[0] = '['
	if string(repo.references[0].Payload) != string(frozen[0].Payload) {
		t.Fatal("context source received an alias to persisted reference bytes")
	}
	configured := applicableConversationContextSources(options.ContextSources, request)
	if len(configured) != 1 || configured[0].ConversationContextSourceDefinition().Key != "selected" {
		t.Fatalf("optional context source selection was ignored: %#v", configured)
	}
}

func TestConversationContextSourcesRefreshTrackChangesAndReauthorizeFrozenInput(t *testing.T) {
	now := time.Date(2026, 9, 15, 8, 0, 0, 0, time.UTC)
	stable := &contextSourceTestValue{
		definition: contextSourceDefinition("project", sdk.ConversationContextKindProjectInstructions, sdk.ConversationContextRefreshRun, sdk.ConversationContextTrustInstruction, 0, true),
		content:    sdk.ConversationContextSourceContent{Version: "project-v1", Content: "Use the repository coding rules.", UpdatedAt: now},
	}
	dynamic := &contextSourceTestValue{
		definition: contextSourceDefinition("record", sdk.ConversationContextKindBusinessRecord, sdk.ConversationContextRefreshStep, sdk.ConversationContextTrustData, 10, false),
		content:    sdk.ConversationContextSourceContent{Version: "record-v1", Content: "quarter=Q3", UpdatedAt: now},
	}
	repo := &contextSourceTestRepository{input: "use the corrected quarter"}
	batcher := &contextSourceTestBatcher{sources: map[string]*contextSourceTestValue{"project": stable, "record": dynamic}}
	s := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{repo: repo, options: ConversationOptions{ContextBytes: 8192, ContextSources: []sdk.ConversationContextSource{stable, dynamic}, ContextSourceBatcher: batcher}}})
	if err := prepareConversationContextSources(&s.options); err != nil {
		t.Fatal(err)
	}
	ordinary := persistence.ConversationClaim{Authority: sdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "user"}, Run: sdk.ConversationRun{ID: "run", ConversationID: "conversation", UserSeq: 7}}
	if messages, manifest, err := s.initialConversationContextSources(t.Context(), ordinary); err != nil || len(messages) != 0 || manifest != nil || stable.reads != 0 || dynamic.reads != 0 {
		t.Fatal("task-scoped sources leaked into an ordinary conversation", manifest, err)
	}
	claim := persistence.ConversationClaim{Authority: sdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "user"}, Run: sdk.ConversationRun{ID: "run", ConversationID: "conversation", UserSeq: 7, BackgroundTask: &sdk.ConversationTaskExecution{TaskID: "task"}}}
	messages, manifest, err := s.initialConversationContextSources(t.Context(), claim)
	if err != nil || len(messages) != 2 || manifest == nil {
		t.Fatal("initial registered context was not assembled", manifest, err)
	}
	if batcher.readBatches != 1 || batcher.authorizeBatches != 1 {
		t.Fatalf("registered source collection did not use one read/authorization batch: reads=%d auth=%d", batcher.readBatches, batcher.authorizeBatches)
	}
	if messages[0].Role != "system" || messages[1].Role != agentharness.ContextDataRole {
		t.Fatalf("registered instruction/data roles were not mechanically separated: %#v", messages)
	}
	stableFragment, _ := decodeContextFragmentPayload(t, messages[0].Content)
	dynamicFragment, _ := decodeContextFragmentPayload(t, messages[1].Content)
	if stableFragment.Trust() != agentharness.ContextTrustPolicyInstruction || dynamicFragment.Trust() != agentharness.ContextTrustUntrustedData {
		t.Fatal("source trust was not explicitly framed", messages)
	}
	for index := range manifest.Sources {
		manifest.Sources[index].MessageIndex = index
	}
	input := sdk.ConversationStepRequest{
		Context:       manifest,
		Messages:      append(messages, sdk.ConversationStepMessage{Role: "user", Content: "keep this exact user correction"}),
		ModelIdentity: sdk.ConversationModelIdentity{Provider: "test", Protocol: "test", Model: "test", Fingerprint: "model-v1"},
	}
	updateConversationContextHashes(&input)
	stableHash, dynamicHash := input.Context.StablePrefixHash, input.Context.DynamicHash
	if len(stableHash) != 64 || len(dynamicHash) != 64 {
		t.Fatal("context partitions were not fingerprinted")
	}

	stepZero, err := s.refreshConversationContextSources(t.Context(), claim, input, 0)
	if err != nil || stable.reads != 1 || dynamic.reads != 1 {
		t.Fatal("step zero reread a run-frozen source", stable.reads, dynamic.reads, err)
	}
	dynamic.content = sdk.ConversationContextSourceContent{Version: "record-v1", Content: "quarter=Q2", UpdatedAt: now.Add(time.Minute)}
	if _, err = s.refreshConversationContextSources(t.Context(), claim, stepZero, 1); err == nil || !strings.Contains(err.Error(), "context_source_changed") {
		t.Fatal("one source version was allowed to identify different content", err)
	}
	dynamic.content = sdk.ConversationContextSourceContent{Version: "record-v2", Content: "quarter=Q2", UpdatedAt: now.Add(time.Minute)}
	stepOne, err := s.refreshConversationContextSources(t.Context(), claim, stepZero, 1)
	if err != nil || stable.reads != 1 || dynamic.reads != 3 || len(stepOne.Context.Changes) != 1 {
		t.Fatal("step source update was not recorded", stable.reads, dynamic.reads, stepOne.Context, err)
	}
	updateConversationContextHashes(&stepOne)
	if stepOne.Context.StablePrefixHash != stableHash || stepOne.Context.DynamicHash == dynamicHash || stepOne.Messages[len(stepOne.Messages)-1].Content != "keep this exact user correction" {
		t.Fatal("dynamic refresh changed the stable prefix or user correction")
	}
	if err = s.reauthorizeConversationContextSources(t.Context(), claim, stepOne.Context, stepOne.Messages, "step", 1); err != nil {
		t.Fatal("current frozen context was not reauthorized", err)
	}
	repo.snapshot = &persistence.ConversationSourceSnapshot{
		Authority: claim.Authority,
		Run:       claim.Run,
		Input:     &sdk.ConversationModelRequest{Sources: &sdk.ConversationSources{Version: 1}},
		StepContexts: []persistence.ConversationStepContext{{
			Step: 1, Context: stepOne.Context, Messages: stepOne.Messages,
		}},
	}
	ref := sdk.ConversationRunReference{ConversationID: claim.Run.ConversationID, RunID: claim.Run.ID}
	if _, err = s.sourceAudit(claim.Authority, claim.Run.ConversationID).run(t.Context(), ref); err != nil {
		t.Fatal("historical reuse did not reauthorize its registered context", err)
	}

	tampered := stepOne
	tampered.Messages = append([]sdk.ConversationStepMessage(nil), stepOne.Messages...)
	tampered.Messages[stepOne.Context.Sources[1].MessageIndex].Content += " forged"
	if err = s.reauthorizeConversationContextSources(t.Context(), claim, tampered.Context, tampered.Messages, "step", 1); err == nil || !strings.Contains(err.Error(), "context_source_changed") {
		t.Fatal("tampered frozen context was accepted", err)
	}
	revoked := errors.New("record access revoked")
	dynamic.revoked = revoked
	if err = s.reauthorizeConversationContextSources(t.Context(), claim, stepOne.Context, stepOne.Messages, "step", 1); !errors.Is(err, revoked) {
		t.Fatal("current source revocation did not block model reuse", err)
	}
	if _, err = s.sourceAudit(claim.Authority, claim.Run.ConversationID).run(t.Context(), ref); !errors.Is(err, revoked) {
		t.Fatal("source revocation did not block historical reply reuse", err)
	}
}

func TestConversationContextSourcesUseOneCollectionBoundaryAndPreserveAllErrors(t *testing.T) {
	now := time.Date(2026, 12, 4, 8, 0, 0, 0, time.UTC)
	sources := make([]sdk.ConversationContextSource, 10)
	values := make(map[string]*contextSourceTestValue, len(sources))
	for index := range sources {
		key := fmt.Sprintf("source-%02d", index)
		value := &contextSourceTestValue{
			definition: sdk.ConversationContextSourceDefinition{
				Key: key, Kind: sdk.ConversationContextKindHostData, Scope: sdk.ConversationContextScopeConversation,
				Refresh: sdk.ConversationContextRefreshRun, Trust: sdk.ConversationContextTrustData, Order: index, MaxBytes: 256,
			},
			content: sdk.ConversationContextSourceContent{Version: "v1", Content: "value=" + key, UpdatedAt: now},
		}
		sources[index], values[key] = value, value
	}
	batcher := &contextSourceTestBatcher{sources: values}
	service := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{repo: &contextSourceTestRepository{input: "use the corrected quarter"},
		options: ConversationOptions{ContextBytes: 8192, ContextSources: sources, ContextSourceBatcher: batcher}},
	})
	if err := prepareConversationContextSources(&service.options); err != nil {
		t.Fatal(err)
	}
	claim := persistence.ConversationClaim{
		Authority: sdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "user"},
		Run:       sdk.ConversationRun{ID: "run", ConversationID: "conversation", UserSeq: 7},
	}
	messages, manifest, err := service.initialConversationContextSources(t.Context(), claim)
	if err != nil {
		t.Fatal(err)
	}
	if len(messages) != 10 || manifest == nil || batcher.readBatches != 1 || batcher.authorizeBatches != 1 {
		t.Fatalf("messages=%d read_batches=%d authorize_batches=%d", len(messages), batcher.readBatches, batcher.authorizeBatches)
	}
	for index, reference := range manifest.Sources {
		manifest.Sources[index].MessageIndex = index
		value := values[reference.Key]
		if value.singleReads != 0 || value.singleAuthorizes != 0 {
			t.Fatalf("source %q used single I/O: read=%d authorize=%d", reference.Key, value.singleReads, value.singleAuthorizes)
		}
	}
	callErr := errors.New("authorization transport failed after item results")
	itemErr := errors.New("source revoked")
	batcher.authorizeCallErr = callErr
	values[manifest.Sources[4].Key].revoked = itemErr
	if err = service.reauthorizeConversationContextSources(t.Context(), claim, manifest, messages, "reply", 0); !errors.Is(err, callErr) || !errors.Is(err, itemErr) {
		t.Fatalf("batch errors were not preserved: %v", err)
	}
}

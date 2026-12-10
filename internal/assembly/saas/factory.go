package saas

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	agentlifecycle "github.com/domainry/domainry-agent-sdk/lifecycle"
	"github.com/domainry/domainry-agent-sdk/modulehost"
	agentpersistence "github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-agent-sdk/saashost"
	agentapplication "github.com/domainry/domainry-agent/internal/application"
	"github.com/domainry/domainry-agent/internal/capability"
	agentcomposition "github.com/domainry/domainry-agent/internal/composition"
	enterprisetask "github.com/domainry/domainry-agent/internal/enterprise/task"
	"github.com/domainry/domainry-agent/internal/harness"
	agenthttp "github.com/domainry/domainry-agent/internal/transport/http/module"
	actioncontract "github.com/domainry/domainry-foundation/action"
	"github.com/domainry/domainry-foundation/modulehttp"
	"github.com/domainry/domainry-foundation/telemetry"
	lifecyclecontract "github.com/domainry/domainry-lifecycle-sdk/contract"
)

const maxResponseBytes = 2 << 20

type Options struct {
	BaseURL, APIKey string
	Timeout         time.Duration
	Client          *http.Client
	ReleaseDigest   harness.Digest
}

func OptionsFromEnvironment() Options {
	return Options{BaseURL: os.Getenv("AGENT_SAAS_BASE_URL"), APIKey: os.Getenv("AGENT_SAAS_API_KEY"), Timeout: 120 * time.Second, ReleaseDigest: harness.Digest(strings.TrimSpace(os.Getenv("AGENT_RELEASE_MANIFEST_DIGEST")))}
}

type Factory struct{ options Options }

func NewFactory(options Options) *Factory { return &Factory{options: options} }
func (f *Factory) Open(context.Context, agentsdk.ApplicationRef) (agentsdk.Binding, error) {
	return nil, fmt.Errorf("Agent SaaS host is required")
}
func (f *Factory) OpenSaaS(ctx context.Context, app agentsdk.ApplicationRef, host saashost.Host) (agentsdk.Binding, error) {
	if err := app.Validate(); err != nil {
		return nil, err
	}
	if host == nil || host.RuntimeID() != app.RuntimeID {
		return nil, fmt.Errorf("Agent SaaS host identity mismatch")
	}
	client := newClient(f.options)
	descriptor, err := client.descriptor(ctx)
	if err != nil {
		return nil, err
	}
	if err := descriptor.Validate(); err != nil {
		return nil, err
	}
	if descriptor.Mode != agentsdk.DeploymentModeSaaS {
		return nil, fmt.Errorf("Agent SaaS endpoint returned mode %q", descriptor.Mode)
	}
	binding := &binding{client: client, descriptor: descriptor, tasks: taskRepository{client: client}}
	if binding.descriptor.HasCapability("execution.state") {
		taskState := agentapplication.NewTaskStateService(binding.tasks)
		interactiveState := agentapplication.NewInteractiveStateService(binding.tasks)
		if err = taskState.ValidateHarnessCapabilities(); err != nil {
			return nil, fmt.Errorf("compile SaaS Task Harness capabilities: %w", err)
		}
		if err = interactiveState.ValidateHarnessCapabilities(); err != nil {
			return nil, fmt.Errorf("compile SaaS Interactive Harness capabilities: %w", err)
		}
		if interactiveState.HarnessCapabilityDigest() != taskState.HarnessCapabilityDigest() {
			return nil, fmt.Errorf("SaaS Task and Interactive Harness capability digests differ")
		}
		binding.taskState, binding.interactive = taskState, interactiveState
		slog.InfoContext(ctx, "compiled Agent Harness capabilities", "digest", taskState.HarnessCapabilityDigest(), "task_state_digest", taskState.StateCapabilityDigest(), "interactive_state_digest", interactiveState.StateCapabilityDigest())
	}
	if binding.descriptor.HasCapability(agentsdk.CapabilityTaskStart) {
		// Legacy provider RPC remains callable for old descriptors, but the
		// durable worker only starts when its storage capability is advertised.
		state := binding.taskState
		if state == nil {
			compiled := agentapplication.NewTaskStateService(binding.tasks)
			if err = compiled.ValidateHarnessCapabilities(); err != nil {
				return nil, fmt.Errorf("compile SaaS Task Harness capabilities: %w", err)
			}
			state = compiled
		}
		binding.taskExecution = agentapplication.NewTaskExecutionService(state, client, "")
		if err = binding.taskExecution.ValidateExecutionCapabilities(); err != nil {
			return nil, fmt.Errorf("compile SaaS Task execution capabilities: %w", err)
		}
		slog.InfoContext(ctx, "compiled Task execution capabilities", "digest", binding.taskExecution.ExecutionCapabilityDigest())
		releaseDigest := f.options.ReleaseDigest
		if releaseDigest == "" {
			releaseDigest = harness.DevelopmentReleaseDigest()
		}
		if !releaseDigest.Valid() {
			return nil, fmt.Errorf("AGENT_RELEASE_MANIFEST_DIGEST must be a lowercase SHA-256 digest")
		}
		if err = binding.taskExecution.ConfigureReleaseDigest(releaseDigest); err != nil {
			return nil, err
		}
	}
	if binding.descriptor.HasCapability("dialog.state") && binding.descriptor.HasCapability("execution.state") {
		adapter, err := agenthttp.NewAdapter(binding)
		if err != nil {
			return nil, err
		}
		binding.adapters = []modulehttp.Adapter{adapter}
	}
	for _, capability := range descriptor.Capabilities {
		if capability == agentsdk.CapabilityConversationV1 {
			binding.conversations = &conversationClient{client: client, runtimeID: app.RuntimeID}
			binding.conversationAdapter, err = agenthttp.NewConversationAdapter(binding.conversations, app.RuntimeID)
			if err != nil {
				return nil, err
			}
			binding.adapters = append(binding.adapters, binding.conversationAdapter)
		}
	}
	if binding.taskExecution != nil && binding.descriptor.HasCapability("execution.state") {
		binding.interactiveRunSlot, err = agentapplication.NewRunExecutionSourceSlot("interactive")
		if err != nil {
			return nil, fmt.Errorf("assemble SaaS Interactive Run source slot: %w", err)
		}
		binding.runExecution, err = agentapplication.NewRunExecutionRuntime(2, 5*time.Second, agentapplication.NewTaskRunExecutionSource(binding.taskExecution), binding.interactiveRunSlot)
		if err != nil {
			return nil, fmt.Errorf("assemble SaaS Agent Run execution runtime: %w", err)
		}
		if err = binding.runExecution.Start(ctx); err != nil {
			return nil, fmt.Errorf("start SaaS Agent Run execution runtime: %w", err)
		}
	}
	return binding, nil
}

type binding struct {
	client              *client
	descriptor          agentsdk.Descriptor
	tasks               taskRepository
	taskExecution       *agentapplication.TaskExecutionService
	runExecution        *agentapplication.RunExecutionRuntime
	interactiveRunSlot  *agentapplication.RunExecutionSourceSlot
	taskState           agentpersistence.AgentTaskStateService
	interactive         agentpersistence.AgentInteractiveStateService
	adapters            []modulehttp.Adapter
	conversations       agentsdk.ConversationService
	conversationAdapter modulehttp.Adapter
}

func (b *binding) Conversations() agentsdk.ConversationService { return b.conversations }
func (b *binding) Descriptor() agentsdk.Descriptor             { return b.descriptor }
func (b *binding) TaskRunner() agentsdk.TaskRunner {
	if b.taskExecution == nil {
		return nil
	}
	return b.taskExecution
}
func (b *binding) InteractiveRunner() agentsdk.InteractiveRunner {
	if !b.descriptor.HasCapability(agentsdk.CapabilityInteractiveRun) {
		return nil
	}
	return b.client
}
func (b *binding) DialogState() agentsdk.AgentDialogStateService {
	if !b.descriptor.HasCapability("dialog.state") {
		return nil
	}
	return b.client
}
func (b *binding) AgentTaskState() agentpersistence.AgentTaskStateService { return b.taskState }
func (b *binding) AgentInteractiveState() agentpersistence.AgentInteractiveStateService {
	return b.interactive
}
func (b *binding) HTTPAdapters() []modulehttp.Adapter {
	return append([]modulehttp.Adapter(nil), b.adapters...)
}
func (*binding) AuthorizationActions() ([]actioncontract.ActionDefinition, error) {
	return capability.AuthorizationActions()
}
func (b *binding) BindApplicationHost(host modulehost.ApplicationHost) error {
	if !b.descriptor.HasCapability(agentsdk.CapabilityTaskStart) && !b.descriptor.HasCapability(agentsdk.CapabilityInteractiveRun) {
		return nil
	}
	adapter, err := agentcomposition.BindApplicationAdapter(agentcomposition.ApplicationAdapterDependencies{
		Binding: b, DialogState: b.client, TaskState: b.taskState, InteractiveState: b.interactive,
		ToolLedger: b.tasks, TaskExecution: b.taskExecution, InteractiveRunner: b.client, Host: host,
		InteractiveRunSlot: b.interactiveRunSlot,
	})
	if err != nil {
		return err
	}
	b.adapters = []modulehttp.Adapter{adapter}
	if b.conversationAdapter != nil {
		b.adapters = append(b.adapters, b.conversationAdapter)
	}
	return nil
}
func (b *binding) DefinitionRepository() agentpersistence.DefinitionRepository { return b.client }
func (b *binding) AgentStateRepository() agentpersistence.AgentStateRepository { return b.client }
func (b *binding) AgentTaskRunRepository() agentpersistence.AgentTaskRunRepository {
	return b.tasks
}
func (b *binding) LifecycleExecutor(archives lifecyclecontract.ArchiveWriter) lifecyclecontract.OwnerLifecycleExecutor {
	return agentapplication.NewLifecycleExecutor(b.client, archives)
}
func (b *binding) Close(ctx context.Context) error {
	if b != nil && b.runExecution != nil {
		_, err := b.runExecution.Drain(ctx)
		return err
	}
	return nil
}

var _ modulehost.ApplicationHostBinder = (*binding)(nil)
var _ agentlifecycle.Binding = (*binding)(nil)
var _ agentsdk.Binding = (*binding)(nil)
var _ modulehttp.Provider = (*binding)(nil)
var _ actioncontract.Provider = (*binding)(nil)

type client struct {
	baseURL, apiKey string
	http            *http.Client
}

func newClient(options Options) *client {
	timeout := options.Timeout
	if timeout <= 0 {
		timeout = 120 * time.Second
	}
	httpClient := options.Client
	if httpClient == nil {
		httpClient = &http.Client{Timeout: timeout}
	}
	cloned := *httpClient
	if cloned.Timeout <= 0 {
		cloned.Timeout = timeout
	}
	cloned.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &client{baseURL: strings.TrimRight(strings.TrimSpace(options.BaseURL), "/"), apiKey: strings.TrimSpace(options.APIKey), http: telemetry.InstrumentHTTPClientWithOptions(&cloned, "github.com/domainry/domainry-agent/internal/assembly/saas", telemetry.HTTPClientInstrumentationOptions{DisableDiagnosticContent: true})}
}

func (c *client) validEndpoint() bool {
	if c == nil || c.apiKey == "" {
		return false
	}
	value, err := url.Parse(c.baseURL)
	return err == nil && value.Hostname() != "" && value.User == nil && value.RawQuery == "" && !value.ForceQuery && value.Fragment == "" &&
		(value.Path == "" || value.Path == "/") && (value.Scheme == "https" || value.Scheme == "http")
}
func (c *client) descriptor(ctx context.Context) (agentsdk.Descriptor, error) {
	var value agentsdk.Descriptor
	err := c.call(ctx, http.MethodGet, "/agent/v1/descriptor", nil, "", &value)
	return value, err
}
func (c *client) TaskModelSnapshot(context.Context) (harness.SnapshotRef, error) {
	if !c.validEndpoint() {
		return harness.SnapshotRef{}, fmt.Errorf("Agent SaaS route is unavailable")
	}
	route := sha256.Sum256([]byte(c.baseURL))
	return enterprisetask.FreezeSnapshotReference("saas-task-provider", "1", struct {
		Kind        string `json:"kind"`
		RouteDigest string `json:"route_digest"`
	}{Kind: "saas-agent-provider", RouteDigest: hex.EncodeToString(route[:])})
}
func (c *client) InteractiveModelSnapshot(ctx context.Context) (harness.SnapshotRef, error) {
	return c.TaskModelSnapshot(ctx)
}
func (c *client) Start(ctx context.Context, request agentsdk.TaskRequest) (agentsdk.TaskResult, error) {
	var value agentsdk.TaskResult
	err := c.call(ctx, http.MethodPost, "/agent/v1/task-runs", request, request.IdempotencyKey, &value)
	return value, err
}
func (c *client) Poll(ctx context.Context, id, key string) (agentsdk.TaskResult, error) {
	var value agentsdk.TaskResult
	err := c.call(ctx, http.MethodGet, "/agent/v1/task-runs/"+url.PathEscape(strings.TrimSpace(id)), nil, key, &value)
	return value, err
}
func (c *client) Cancel(ctx context.Context, id, key string) (agentsdk.TaskResult, error) {
	var value agentsdk.TaskResult
	err := c.call(ctx, http.MethodPost, "/agent/v1/task-runs/"+url.PathEscape(strings.TrimSpace(id))+"/cancel", map[string]any{}, key, &value)
	return value, err
}
func (c *client) Run(ctx context.Context, request agentsdk.InteractiveRequest) (agentsdk.InteractiveResult, error) {
	var value agentsdk.InteractiveResult
	err := c.call(ctx, http.MethodPost, "/agent/v1/interactive-runs", request, request.IdempotencyKey, &value)
	return value, err
}

func (c *client) ListSessions(ctx context.Context, query agentsdk.AgentSessionQuery, authority agentsdk.AgentAuthority) ([]agentsdk.AgentSession, error) {
	var value []agentsdk.AgentSession
	err := c.call(ctx, http.MethodPost, "/agent/v1/dialog-state/sessions/query", struct {
		Query     agentsdk.AgentSessionQuery `json:"query"`
		Authority agentsdk.AgentAuthority    `json:"authority"`
	}{Query: query, Authority: authority}, "", &value)
	return value, err
}

func (c *client) UpsertSession(ctx context.Context, input agentsdk.AgentSessionUpsertRequest, authority agentsdk.AgentAuthority) (agentsdk.AgentSession, error) {
	var value agentsdk.AgentSession
	err := c.call(ctx, http.MethodPost, "/agent/v1/dialog-state/sessions/upsert", struct {
		Input     agentsdk.AgentSessionUpsertRequest `json:"input"`
		Authority agentsdk.AgentAuthority            `json:"authority"`
	}{Input: input, Authority: authority}, "", &value)
	return value, err
}

func (c *client) SetSessionArchived(ctx context.Context, externalID string, archived bool, authority agentsdk.AgentAuthority) (agentsdk.AgentSession, error) {
	var value agentsdk.AgentSession
	err := c.call(ctx, http.MethodPost, "/agent/v1/dialog-state/sessions/"+url.PathEscape(strings.TrimSpace(externalID))+"/archive", struct {
		Archived  bool                    `json:"archived"`
		Authority agentsdk.AgentAuthority `json:"authority"`
	}{Archived: archived, Authority: authority}, "", &value)
	return value, err
}

func (c *client) ListProposals(ctx context.Context, status string, authority agentsdk.AgentAuthority) ([]agentsdk.AgentProposal, error) {
	var value []agentsdk.AgentProposal
	err := c.call(ctx, http.MethodPost, "/agent/v1/dialog-state/proposals/query", struct {
		Status    string                  `json:"status,omitempty"`
		Authority agentsdk.AgentAuthority `json:"authority"`
	}{Status: status, Authority: authority}, "", &value)
	return value, err
}

func (c *client) GetProposal(ctx context.Context, proposalID string, authority agentsdk.AgentAuthority) (agentsdk.AgentProposal, error) {
	var value agentsdk.AgentProposal
	err := c.call(ctx, http.MethodPost, "/agent/v1/dialog-state/proposals/"+url.PathEscape(strings.TrimSpace(proposalID))+"/get", struct {
		Authority agentsdk.AgentAuthority `json:"authority"`
	}{Authority: authority}, "", &value)
	return value, err
}

func (c *client) StoreProposal(ctx context.Context, proposal agentsdk.AgentProposal) (agentsdk.AgentProposal, error) {
	var value agentsdk.AgentProposal
	err := c.call(ctx, http.MethodPost, "/agent/v1/dialog-state/proposals/store", proposal, "", &value)
	return value, err
}

func (c *client) DecideProposal(ctx context.Context, decision agentsdk.AgentProposalDecision, authority agentsdk.AgentAuthority) (agentsdk.AgentProposal, error) {
	var value agentsdk.AgentProposal
	err := c.call(ctx, http.MethodPost, "/agent/v1/dialog-state/proposals/decide", struct {
		Decision  agentsdk.AgentProposalDecision `json:"decision"`
		Authority agentsdk.AgentAuthority        `json:"authority"`
	}{Decision: decision, Authority: authority}, "", &value)
	return value, err
}
func (c *client) call(ctx context.Context, method, path string, payload any, key string, out any) (returnErr error) {
	if !c.validEndpoint() {
		return fmt.Errorf("Agent SaaS is not configured")
	}
	var body io.Reader
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		body = bytes.NewReader(raw)
	}
	ctx = telemetry.WithHTTPClientDependency(ctx, "agent.remote", telemetry.HTTPDependencyRemoteSDK)
	request, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, body)
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "Bearer "+c.apiKey)
	request.Header.Set("Accept", "application/json")
	if payload != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	if strings.TrimSpace(key) != "" {
		request.Header.Set("Idempotency-Key", strings.TrimSpace(key))
	}
	response, err := c.http.Do(request)
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := response.Body.Close(); closeErr != nil {
			returnErr = errors.Join(returnErr, fmt.Errorf("close Agent SaaS response body: %w", closeErr))
		}
	}()
	responseLimit := maxResponseBytes
	if path == "/agent/v1/conversations/attachments_download" && response.StatusCode/100 == 2 {
		responseLimit = 24 << 20
	}
	raw, err := io.ReadAll(io.LimitReader(response.Body, int64(responseLimit)+1))
	if err != nil {
		return err
	}
	if len(raw) > responseLimit {
		return fmt.Errorf("Agent SaaS response exceeds %d bytes", responseLimit)
	}
	if response.StatusCode/100 != 2 {
		var taskDecodeErr error
		if out != nil {
			taskDecodeErr = json.Unmarshal(raw, out)
		}
		if task, ok := out.(*agentsdk.TaskResult); taskDecodeErr == nil && ok && strings.TrimSpace(task.ErrorCode) != "" {
			return &agentsdk.Error{
				Class:     agentsdk.ErrorClass(strings.TrimSpace(task.ErrorClass)),
				Code:      strings.TrimSpace(task.ErrorCode),
				Retryable: task.Retryable || response.StatusCode == http.StatusTooManyRequests || response.StatusCode >= 500,
			}
		}
		var failure struct {
			Code, Message string
		}
		failureDecodeErr := json.Unmarshal(raw, &failure)
		if failureDecodeErr == nil && failure.Code != "" {
			return &agentsdk.Error{Class: agentHTTPErrorClass(response.StatusCode), Code: failure.Code, Message: failure.Message, Retryable: response.StatusCode >= 500}
		}
		httpErr := &agentsdk.Error{Class: agentsdk.ErrorClassInternal, Code: fmt.Sprintf("agent.saas.http_%d", response.StatusCode), Message: fmt.Sprintf("Agent SaaS returned HTTP %d", response.StatusCode), Retryable: response.StatusCode == http.StatusTooManyRequests || response.StatusCode >= 500}
		if taskDecodeErr != nil && failureDecodeErr != nil {
			return errors.Join(httpErr,
				fmt.Errorf("decode Agent SaaS typed error response: %w", taskDecodeErr),
				fmt.Errorf("decode Agent SaaS generic error response: %w", failureDecodeErr),
			)
		}
		return httpErr
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("decode Agent SaaS response: %w", err)
	}
	return nil
}

func agentHTTPErrorClass(status int) agentsdk.ErrorClass {
	switch status {
	case http.StatusBadRequest, http.StatusUnprocessableEntity, http.StatusRequestEntityTooLarge:
		return agentsdk.ErrorClassBadRequest
	case http.StatusUnauthorized, http.StatusForbidden:
		return agentsdk.ErrorClassForbidden
	case http.StatusNotFound:
		return agentsdk.ErrorClassNotFound
	case http.StatusConflict, http.StatusPreconditionFailed:
		return agentsdk.ErrorClassConflict
	case http.StatusTooManyRequests:
		return agentsdk.ErrorClassRateLimited
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return agentsdk.ErrorClassUnavailable
	default:
		return agentsdk.ErrorClassInternal
	}
}

var _ agentsdk.Factory = (*Factory)(nil)
var _ saashost.Factory = (*Factory)(nil)
var _ agentsdk.TaskRunner = (*client)(nil)
var _ agentsdk.InteractiveRunner = (*client)(nil)
var _ agentsdk.AgentDialogStateService = (*client)(nil)
var _ agentsdk.AgentDialogStateBinding = (*binding)(nil)
var _ agentpersistence.ExecutionStateBinding = (*binding)(nil)
var _ modulehttp.Provider = (*binding)(nil)

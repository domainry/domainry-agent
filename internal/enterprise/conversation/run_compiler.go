package conversation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	agentpersistence "github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-agent/internal/harness"
)

var ErrRunCompileInvalid = errors.New("conversation Run compilation invalid")

// RunRepository is the Enterprise-owned admission port. The compiled Harness
// envelope and the Conversation projection must enter persistence in the same
// transaction so a Worker can never claim a projection without its frozen Run.
type RunRepository interface {
	agentpersistence.ConversationRepository
	EnqueueConversationRun(context.Context, agentsdk.Conversation, agentsdk.ConversationSend, agentsdk.ConversationAuthority, harness.RunEnvelope) (agentsdk.ConversationRun, error)
	DeferConversationRunRetry(context.Context, agentpersistence.ConversationClaim, time.Time) error
}

type RunCompileRequest struct {
	RunID            harness.RunID
	Mode             harness.RunMode
	ConversationID   string
	Send             agentsdk.ConversationSend
	Authority        agentsdk.ConversationAuthority
	Agent            harness.SnapshotRef
	Model            harness.SnapshotRef
	ToolCatalog      harness.SnapshotRef
	HandlerDigest    harness.Digest
	ReleaseDigest    harness.Digest
	PolicyRevision   string
	Policy           any
	RetryPolicy      harness.RetryPolicy
	BudgetPolicy     harness.BudgetPolicy
	SpecMemoryPolicy harness.MemoryPolicy
	RunMemoryPolicy  harness.MemoryPolicy
	BusinessInput    any
	Parent           *harness.RunReference
}

// BackgroundRunAdmission contains only facts already frozen by Enterprise.
// Persistence may ask the compiler to bind these facts while holding its
// admission transaction, so implementations must remain deterministic and
// must not perform Repository, Provider, Tool, clock, or network I/O.
type BackgroundRunAdmission struct {
	Task      agentsdk.ConversationTask
	Run       agentsdk.ConversationRun
	Message   agentsdk.ConversationMessage
	Authority agentsdk.ConversationAuthority
}

type BackgroundRunEnvelopeCompiler interface {
	CompileBackgroundConversationRun(context.Context, BackgroundRunAdmission) (harness.RunEnvelope, error)
}

type PeerRunAdmission struct {
	Delegation agentsdk.ConversationDelegation
	Peer       agentsdk.ConversationAgentMessage
	Task       *agentsdk.ConversationTask
	Run        agentsdk.ConversationRun
	Message    agentsdk.ConversationMessage
	Authority  agentsdk.ConversationAuthority
}

type PeerRunEnvelopeCompiler interface {
	CompilePeerConversationRun(context.Context, PeerRunAdmission) (harness.RunEnvelope, error)
}

type RunCompiler struct{}

func NewRunCompiler() *RunCompiler { return &RunCompiler{} }

type runInputV1 struct {
	ConversationID  string         `json:"conversation_id"`
	RuntimeID       string         `json:"runtime_id"`
	TenantID        string         `json:"tenant_id"`
	ActorID         string         `json:"actor_id"`
	ClientMessageID string         `json:"client_message_id"`
	ContentDigest   harness.Digest `json:"content_digest"`
}

type runInputContentV1 struct {
	Message    string                              `json:"message"`
	Content    []agentsdk.ConversationContentBlock `json:"content,omitempty"`
	References []agentsdk.ConversationReference    `json:"references,omitempty"`
	WriteScope *agentsdk.ConversationWriteScope    `json:"write_scope,omitempty"`
	Business   any                                 `json:"business,omitempty"`
}

func (compiler *RunCompiler) Compile(request RunCompileRequest) (harness.RunEnvelope, error) {
	if compiler == nil || !request.ReleaseDigest.Valid() || !request.RetryPolicy.Valid() || !request.BudgetPolicy.Valid() || strings.TrimSpace(request.ConversationID) == "" || !request.Authority.Known || strings.TrimSpace(request.Authority.RuntimeID) == "" || strings.TrimSpace(request.Authority.TenantID) == "" || strings.TrimSpace(request.Authority.UserID) == "" || strings.TrimSpace(request.Send.ClientMessageID) == "" {
		return harness.RunEnvelope{}, ErrRunCompileInvalid
	}
	switch request.Mode {
	case harness.RunModeInteractive, harness.RunModeBackground, harness.RunModeDelegated:
	default:
		return harness.RunEnvelope{}, ErrRunCompileInvalid
	}
	content, err := json.Marshal(runInputContentV1{Message: request.Send.Message, Content: request.Send.Content, References: request.Send.References, WriteScope: request.Send.WriteScope, Business: request.BusinessInput})
	if err != nil {
		return harness.RunEnvelope{}, fmt.Errorf("%w: encode Conversation content identity: %w", ErrRunCompileInvalid, err)
	}
	input, err := harness.FreezeInputSnapshot("enterprise.conversation.run-input", 1, runInputV1{
		ConversationID: request.ConversationID, RuntimeID: request.Authority.RuntimeID, TenantID: request.Authority.TenantID, ActorID: request.Authority.UserID,
		ClientMessageID: request.Send.ClientMessageID, ContentDigest: harness.NewDigest(content),
	})
	if err != nil {
		return harness.RunEnvelope{}, fmt.Errorf("%w: freeze Conversation input: %w", ErrRunCompileInvalid, err)
	}
	spec, err := harness.NewHarnessSpecSnapshotForRelease(request.Agent, request.Model, request.ToolCatalog, request.SpecMemoryPolicy, request.HandlerDigest, request.ReleaseDigest)
	if err != nil {
		return harness.RunEnvelope{}, fmt.Errorf("%w: freeze Harness spec: %w", ErrRunCompileInvalid, err)
	}
	policy, err := harness.NewRunPolicySnapshotWithPolicies(request.PolicyRevision, request.Policy, request.RetryPolicy, request.BudgetPolicy, request.RunMemoryPolicy)
	if err != nil {
		return harness.RunEnvelope{}, fmt.Errorf("%w: freeze Run policy: %w", ErrRunCompileInvalid, err)
	}
	envelope, err := harness.NewRunEnvelope(request.RunID, request.Mode, input, spec, policy, request.Parent)
	if err != nil {
		return harness.RunEnvelope{}, fmt.Errorf("%w: assemble Run envelope: %w", ErrRunCompileInvalid, err)
	}
	return envelope, nil
}

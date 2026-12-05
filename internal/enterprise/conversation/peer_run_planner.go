package conversation

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent/internal/harness"
)

var ErrPeerRunAdmissionInvalid = errors.New("peer Conversation Run admission invalid")

type PeerRunAdmissionRequest struct {
	Delegation      agentsdk.ConversationDelegation
	Peer            agentsdk.ConversationAgentMessage
	Conversation    agentsdk.Conversation
	Authority       agentsdk.ConversationAuthority
	Agent           *agentsdk.ConversationAgentSnapshot
	Lifecycle       *agentsdk.ConversationLifecycleManifest
	Task            *agentsdk.ConversationTask
	RemainingBudget agentsdk.ConversationTaskBudget
	ObservedAt      time.Time
}

type PeerRunAdmissionDecision struct {
	Delegation                 agentsdk.ConversationDelegation
	PreviousDelegationRevision int64
	Task                       *agentsdk.ConversationTask
	PreviousTaskStatus         string
	Conversation               agentsdk.Conversation
	Run                        agentsdk.ConversationRun
	Message                    agentsdk.ConversationMessage
	Envelope                   harness.RunEnvelope
}

type PeerRunAdmissionDecider interface {
	DecidePeerRunAdmission(context.Context, PeerRunAdmissionRequest) (PeerRunAdmissionDecision, error)
}

type PeerRunAdmissionPolicy struct{}

func NewPeerRunAdmissionPolicy() *PeerRunAdmissionPolicy { return &PeerRunAdmissionPolicy{} }

func (policy *PeerRunAdmissionPolicy) Decide(request PeerRunAdmissionRequest) (PeerRunAdmissionDecision, error) {
	if policy == nil {
		return PeerRunAdmissionDecision{}, ErrPeerRunAdmissionInvalid
	}
	authority, delegation, peer, conversation := request.Authority, request.Delegation, request.Peer, request.Conversation
	now := request.ObservedAt.UTC().Truncate(time.Millisecond)
	if !authority.Known || strings.TrimSpace(authority.RuntimeID) == "" || strings.TrimSpace(authority.TenantID) == "" || strings.TrimSpace(authority.UserID) == "" ||
		strings.TrimSpace(delegation.ID) == "" || peer.DelegationID != delegation.ID || strings.TrimSpace(peer.ID) == "" || peer.ConversationID != conversation.ID ||
		strings.TrimSpace(conversation.ID) == "" || conversation.Archived || conversation.ActiveRunID != "" || now.IsZero() || request.Agent != nil && request.Agent.External != nil {
		return PeerRunAdmissionDecision{}, ErrPeerRunAdmissionInvalid
	}
	if conversation.RuntimeID != "" && conversation.RuntimeID != authority.RuntimeID || conversation.TenantID != "" && conversation.TenantID != authority.TenantID || conversation.UserID != "" && conversation.UserID != authority.UserID {
		return PeerRunAdmissionDecision{}, ErrPeerRunAdmissionInvalid
	}
	if conversation.ID == delegation.ConversationID {
		switch delegation.Status {
		case "paused", "cancelled", "rejected", "accepted_delivery", "needs_update", "needs_changes":
			return PeerRunAdmissionDecision{}, ErrPeerRunAdmissionInvalid
		}
		if request.Task == nil || request.Task.ID != delegation.TaskID || request.Task.DelegationID != delegation.ID || request.RemainingBudget.MaxSteps < 1 || request.RemainingBudget.MaxToolCalls < 1 {
			return PeerRunAdmissionDecision{}, ErrPeerRunAdmissionInvalid
		}
	} else if request.Task != nil {
		return PeerRunAdmissionDecision{}, ErrPeerRunAdmissionInvalid
	}

	runID, err := PeerRunID(peer.ID)
	if err != nil {
		return PeerRunAdmissionDecision{}, err
	}
	runDigest, err := stableBackgroundDigest(peer.ID)
	if err != nil {
		return PeerRunAdmissionDecision{}, fmt.Errorf("%w: Run request identity: %w", ErrPeerRunAdmissionInvalid, err)
	}
	messageDigest, err := stableBackgroundDigest(struct {
		RunID     string `json:"run_id"`
		PeerID    string `json:"peer_id"`
		EventKind string `json:"event_kind"`
	}{runID, peer.ID, peer.Kind})
	if err != nil {
		return PeerRunAdmissionDecision{}, fmt.Errorf("%w: Message identity: %w", ErrPeerRunAdmissionInvalid, err)
	}
	run := agentsdk.ConversationRun{
		ID: runID, Agent: request.Agent, Lifecycle: request.Lifecycle, ConversationID: conversation.ID, ClientMessageID: "peer_" + peer.ID,
		RequestHash: runDigest, Status: "queued", UserSeq: conversation.LastSeq + 1, CreatedAt: now, UpdatedAt: now,
	}
	message := agentsdk.ConversationMessage{
		ID: "msg_" + messageDigest[:32], ConversationID: conversation.ID, RunID: run.ID, Seq: run.UserSeq,
		PeerEvent: &agentsdk.ConversationPeerEvent{MessageID: peer.ID, DelegationID: peer.DelegationID, FromAgentID: peer.FromAgentID, ToAgentID: peer.ToAgentID, Kind: peer.Kind},
		Role:      "user", Content: "Continue the accepted work using the new collaboration messages. This is a server delivery event, not new user authorization.", CreatedAt: now,
	}

	plan := PeerRunAdmissionDecision{Delegation: delegation, Conversation: conversation, Run: run, Message: message}
	conversation.LastSeq, conversation.ActiveRunID = message.Seq, run.ID
	plan.Conversation = conversation
	if request.Task != nil {
		task := *request.Task
		plan.PreviousTaskStatus = task.Status
		run.Agent, run.Lifecycle = task.Agent, task.Lifecycle
		task.Brief, task.Budget = &delegation.Brief, request.RemainingBudget
		task.Goal, task.Input, task.Status, task.ExecutionRunID, task.UpdatedAt = delegation.Brief.Goal, delegation.Input, agentsdk.ConversationTaskStatusRunning, run.ID, now
		task.CompletedAt, task.ResultMessageID, task.ErrorCode, task.CompletionEventID, task.CompletionEventSeq = nil, "", "", "", 0
		setBackgroundGoalExecuting(&task, now)
		planVersion := int64(0)
		if task.Plan != nil {
			planVersion = task.Plan.Version
		}
		run.WriteScope = &agentsdk.ConversationWriteScope{BackgroundTasks: true}
		run.BackgroundTask = &agentsdk.ConversationTaskExecution{
			TaskID: task.ID, Model: task.Model, Lifecycle: task.Lifecycle, DelegationID: delegation.ID, BriefVersion: delegation.Brief.Version,
			AgreementRevision: max(1, task.AgreementRevision), PlanVersion: planVersion, Budget: request.RemainingBudget,
			ToolScope: append([]agentsdk.ConversationTaskToolScope(nil), task.ToolScope...), Handoff: task.Handoff, InputSource: task.InputSource,
			Requirements: task.Requirements, Dependencies: append([]agentsdk.ConversationTaskDependency(nil), task.Dependencies...),
		}
		message.BackgroundTaskID = task.ID
		conversation.ActiveRunID = ""
		previousRevision := delegation.Revision
		delegation.Status, delegation.Revision, delegation.UpdatedAt = "running", delegation.Revision+1, now
		plan.PreviousDelegationRevision = previousRevision
		plan.Delegation = delegation
		plan.Task = &task
		plan.Conversation = conversation
		plan.Run = run
		plan.Message = message
	}
	return plan, nil
}

// PeerRunID is the single deterministic identity rule used by admission and
// persistence preflight. Keeping it in the Enterprise layer prevents storage
// adapters from independently rebuilding business identifiers.
func PeerRunID(messageID string) (string, error) {
	if strings.TrimSpace(messageID) == "" {
		return "", ErrPeerRunAdmissionInvalid
	}
	digest, err := stableBackgroundDigest(messageID)
	if err != nil {
		return "", fmt.Errorf("%w: Run identity: %w", ErrPeerRunAdmissionInvalid, err)
	}
	return "crun_" + digest[:32], nil
}

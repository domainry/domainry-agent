package application

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	sdk "github.com/domainry/domainry-agent-sdk"
)

const conversationCollaborationAuthorizationCollectionLimit = 256

type conversationCollaborationBatchAuthorizer interface {
	AuthorizeConversationCollaborations(context.Context, []sdk.ConversationCollaborationAuthorizationRequest) ([]sdk.ConversationCollaborationAuthorization, []error, error)
}

type conversationCollaborationAuthorizationItem struct {
	operations []string
	delegation *sdk.ConversationDelegation
}

type preparedConversationCollaborationAuthorization struct {
	request       sdk.ConversationCollaborationAuthorizationRequest
	granted       []string
	executor      bool
	foreign       bool
	subjectExited bool
}

func (s *conversationCollaborationUseCases) ConversationCollaborationAccess(ctx context.Context, a sdk.ConversationAuthority) (sdk.ConversationCollaborationAuthorization, error) {
	return s.collaborationAuthorization(ctx, sdk.ConversationCollaborationOperations(), nil, a)
}

func (s *conversationCollaborationUseCases) collaborationAuthorization(ctx context.Context, operations []string, d *sdk.ConversationDelegation, a sdk.ConversationAuthority) (sdk.ConversationCollaborationAuthorization, error) {
	var denied sdk.ConversationCollaborationAuthorization
	decisions, itemErrors, err := s.collaborationAuthorizationCollection(ctx, []conversationCollaborationAuthorizationItem{{operations: operations, delegation: d}}, a)
	if err != nil {
		return denied, err
	}
	if itemErrors[0] != nil {
		return denied, itemErrors[0]
	}
	return decisions[0], nil
}

// collaborationAuthorizationCollection owns the complete Agent + Runtime
// authorization boundary for a same-authority resource collection. Local
// participant/executor constraints are prepared per resource, Runtime policy
// is evaluated once through a real batch port, and the two decisions are then
// intersected in memory. It never loops over the singular Runtime method.
func (s *conversationCollaborationUseCases) collaborationAuthorizationCollection(ctx context.Context, items []conversationCollaborationAuthorizationItem, a sdk.ConversationAuthority) ([]sdk.ConversationCollaborationAuthorization, []error, error) {
	decisions := make([]sdk.ConversationCollaborationAuthorization, len(items))
	itemErrors := make([]error, len(items))
	if len(items) == 0 {
		return decisions, itemErrors, nil
	}
	if len(items) > conversationCollaborationAuthorizationCollectionLimit {
		return nil, nil, conversationFailure("bad_request", "collaboration_authorization_batch_too_large")
	}
	if err := s.authorize(a); err != nil {
		return nil, nil, err
	}
	policy := s.options.CollaborationAuthorizer
	if policy == nil {
		return nil, nil, conversationFailure("unavailable", "collaboration_authorization_unavailable")
	}
	agentID := ""
	if peer, ok := ctx.Value(conversationPeerRequestKey{}).(conversationPeerRequest); ok && peer.ConversationID != "" {
		c, err := s.repo.Get(ctx, peer.ConversationID, a)
		if err != nil {
			return nil, nil, err
		}
		agentID = c.AgentID
		if agentID == "" {
			agentID = "default"
		}
	}
	prepared := make([]preparedConversationCollaborationAuthorization, len(items))
	requests := make([]sdk.ConversationCollaborationAuthorizationRequest, 0, len(items))
	requestIndexes := make([]int, 0, len(items))
	for index, item := range items {
		value, err := s.prepareConversationCollaborationAuthorization(ctx, item, a, agentID)
		if err != nil {
			itemErrors[index] = err
			continue
		}
		prepared[index] = value
		requests = append(requests, value.request)
		requestIndexes = append(requestIndexes, index)
	}
	if len(requests) == 0 {
		return decisions, itemErrors, nil
	}
	callCtx, cancel := s.externalCallContext(ctx, 5*time.Second)
	defer cancel()
	policyDecisions := make([]sdk.ConversationCollaborationAuthorization, len(requests))
	policyErrors := make([]error, len(requests))
	if len(requests) == 1 {
		var policyErr error
		policyDecisions[0], policyErr = policy.AuthorizeConversationCollaboration(callCtx, requests[0])
		if policyErr != nil {
			policyErrors[0] = policyErr
		}
	} else {
		batch, ok := policy.(conversationCollaborationBatchAuthorizer)
		if !ok {
			return nil, nil, conversationFailure("unavailable", "collaboration_authorization_batch_unavailable")
		}
		var err error
		policyDecisions, policyErrors, err = batch.AuthorizeConversationCollaborations(callCtx, requests)
		if err != nil {
			return nil, nil, collaborationAuthorizationUnavailable("authorize Conversation collaboration collection", err)
		}
		if len(policyDecisions) != len(requests) || policyErrors != nil && len(policyErrors) != len(requests) {
			return nil, nil, conversationFailure("unavailable", "collaboration_authorization_batch_invalid")
		}
	}
	if callErr := callCtx.Err(); callErr != nil {
		return nil, nil, collaborationAuthorizationUnavailable("authorize Conversation collaboration collection", callErr)
	}
	for resultIndex, itemIndex := range requestIndexes {
		if policyErrors != nil && policyErrors[resultIndex] != nil {
			itemErrors[itemIndex] = collaborationAuthorizationUnavailable(fmt.Sprintf("authorize Conversation collaboration collection item %d", itemIndex), policyErrors[resultIndex])
			continue
		}
		decisions[itemIndex] = finalizeConversationCollaborationAuthorization(prepared[itemIndex], policyDecisions[resultIndex])
	}
	return decisions, itemErrors, nil
}

func (s *conversationCollaborationUseCases) prepareConversationCollaborationAuthorization(ctx context.Context, item conversationCollaborationAuthorizationItem, a sdk.ConversationAuthority, agentID string) (preparedConversationCollaborationAuthorization, error) {
	var prepared preparedConversationCollaborationAuthorization
	for _, operation := range item.operations {
		if sdk.ConversationCollaborationPermission(operation) == nil {
			return prepared, conversationFailure("forbidden", "collaboration_access_denied")
		}
	}
	prepared.request = sdk.ConversationCollaborationAuthorizationRequest{Authority: a, Operations: append([]string(nil), item.operations...), OwnerUserID: a.UserID, AgentID: agentID}
	d := item.delegation
	if d == nil {
		return prepared, nil
	}
	if d.OwnerUserID != "" {
		prepared.request.OwnerUserID = d.OwnerUserID
	}
	prepared.request.DelegationID = d.ID
	prepared.request.FromAgentID = d.FromAgentID
	prepared.request.ToAgentID = d.ToAgentID
	prepared.foreign = d.OwnerUserID != "" && d.OwnerUserID != a.UserID
	prepared.subjectExited = d.SubjectExited
	if !prepared.foreign {
		return prepared, nil
	}
	prepared.granted = participantOperations(*d, a.UserID)
	prepared.executor = delegationExecutor(*d, a)
	needsPublisher := !prepared.executor && len(prepared.granted) > 0
	if prepared.executor {
		for _, operation := range prepared.granted {
			needsPublisher = needsPublisher || slices.Contains(item.operations, operation) && !slices.Contains(delegationExecutorOperations(), operation)
		}
	}
	if needsPublisher {
		if err := s.authorizeParticipantPublisher(ctx, *d, a); err != nil {
			if !prepared.executor || !collaborationDenied(err) {
				return preparedConversationCollaborationAuthorization{}, err
			}
			// Withdrawal of an additional grant removes that grant, while
			// retaining the receiver's independent admitted responsibility.
			prepared.granted = nil
		}
	}
	return prepared, nil
}

func finalizeConversationCollaborationAuthorization(prepared preparedConversationCollaborationAuthorization, decision sdk.ConversationCollaborationAuthorization) sdk.ConversationCollaborationAuthorization {
	if prepared.foreign {
		granted := append([]string(nil), prepared.granted...)
		if prepared.executor {
			granted = append(granted, delegationExecutorOperations()...)
		}
		allowed := make([]string, 0, len(decision.Allowed))
		for _, operation := range decision.Allowed {
			if slices.Contains(granted, operation) {
				allowed = append(allowed, operation)
			}
		}
		decision.Allowed = allowed
	}
	if prepared.subjectExited {
		decision.Allowed = slices.DeleteFunc(decision.Allowed, func(operation string) bool {
			return operation != "view" && operation != "manage"
		})
	}
	return decision
}

func collaborationAuthorizationUnavailable(operation string, cause error) error {
	failure := conversationFailure("unavailable", "collaboration_authorization_unavailable")
	if cause == nil {
		return failure
	}
	return fmt.Errorf("%s: %w", operation, errors.Join(failure, cause))
}

func delegationExecutorOperations() []string {
	return []string{"view", "receive", "communicate", "execution_read", "delivery_read"}
}

func (s *conversationCollaborationUseCases) authorizeCollaborationConversation(ctx context.Context, id, operation string, a sdk.ConversationAuthority) error {
	if s.repositoryCapabilities().collaboration.collaboration == nil {
		return nil
	}
	if err := s.authorize(a); err != nil {
		return err
	}
	c, err := s.repo.Get(ctx, id, a)
	if err != nil {
		return err
	}
	return s.authorizeCollaborationConversationRecord(ctx, c, operation, a)
}

func (s *conversationCollaborationUseCases) authorizeCollaborationConversationRecord(ctx context.Context, c sdk.Conversation, operation string, a sdk.ConversationAuthority) error {
	if s.repositoryCapabilities().collaboration.collaboration == nil {
		return nil
	}
	if c.DelegationID == "" {
		return nil
	}
	return s.authorizeCollaborationID(withConversationCollaborationAuthorizationCache(ctx), c.DelegationID, operation, a)
}

func (audit *conversationSourceAudit) collaborationResult(ctx context.Context, d sdk.ConversationDelegationDetail) error {
	if d.ManagementOnly {
		// A write receipt deliberately omits the execution subject and grant.
		// Resolve current policy facts from the canonical record, never from
		// that projection. Check its exact shape so the flag cannot release
		// other fields, and do not cache rights across later grant changes.
		if d.ID == "" || d.Revision < 1 || mustConversationDigest(d) != mustConversationDigest(delegationManagementReceipt(d.ConversationDelegation)) {
			return conversationFailure("unavailable", "source_reference_invalid")
		}
		repo, err := audit.s.collaborationRepository()
		if err != nil {
			return err
		}
		current, err := repo.ConversationDelegation(ctx, d.ID, audit.a)
		if err != nil {
			return err
		}
		if current.ID != d.ID || current.OwnerUserID != d.OwnerUserID {
			return conversationFailure("unavailable", "source_reference_invalid")
		}
		access, err := audit.s.collaborationAccess(ctx, current, audit.a)
		if err != nil {
			return err
		}
		if !access.View || !access.Manage {
			return conversationFailure("forbidden", "collaboration_access_denied")
		}
		return nil
	}
	access, ok := audit.collaboration[d.ID]
	if !ok {
		var err error
		decisionRecord := d.ConversationDelegation
		if d.OwnerUserID != "" && d.OwnerUserID != audit.a.UserID {
			// Recorded content predates later grants and revocations. A foreign
			// reader's current audience comes from the canonical delegation;
			// history keeps its original contents and source references.
			repo, lookupErr := audit.s.collaborationRepository()
			if lookupErr != nil {
				return lookupErr
			}
			decisionRecord, lookupErr = repo.ConversationDelegation(ctx, d.ID, audit.a)
			if lookupErr != nil {
				return lookupErr
			}
		}
		access, err = audit.s.collaborationAccess(ctx, decisionRecord, audit.a)
		if err != nil {
			return err
		}
		audit.collaboration[d.ID] = access
	}
	// A delivery reader receives the deliberately submitted projection. Its
	// provenance may include the same delegation's working context, which is
	// checked without exposing those raw execution or communication records.
	deliveryScope, _ := ctx.Value(conversationDeliverySourceKey{}).(string)
	projectedDelivery := deliveryScope != "" && deliveryScope == d.ID && access.DeliveryRead && !rawExecutionSource(ctx)
	if !access.View || !projectedDelivery && ((d.Task != nil || d.Handoff != nil) && !access.ExecutionRead || len(d.Messages) > 0 && !access.Communicate) {
		return conversationFailure("forbidden", "collaboration_access_denied")
	}
	delivery := d.Delivery != nil || d.Verification != nil || d.Handoff != nil || len(d.Disagreements) > 0
	for _, assignment := range d.Assignments {
		delivery = delivery || assignment.PreviousDelivery != nil
	}
	if delivery && !access.DeliveryRead {
		return conversationFailure("forbidden", "collaboration_access_denied")
	}
	for _, message := range d.Messages {
		if len(message.Documents) > 0 {
			return conversationFailure("conflict", "agent_message_documents_unsupported")
		}
	}
	return nil
}

func (s *conversationCollaborationUseCases) authorizeCollaboration(ctx context.Context, operation string, d *sdk.ConversationDelegation, a sdk.ConversationAuthority) error {
	decision, err := s.collaborationAuthorization(ctx, []string{operation}, d, a)
	if err != nil {
		return err
	}
	if !slices.Contains(decision.Allowed, operation) {
		return conversationFailure("forbidden", "collaboration_access_denied")
	}
	return nil
}

func collaborationUpdateOperation(in sdk.ConversationDelegationUpdate) string {
	switch in.Action {
	case "set_participants":
		return "share"
	case "deliver", "reject":
		return "receive"
	case "republish_delivery", "republish_contract":
		return "share"
	case "disagreement":
		if in.Disagreement != nil && in.Disagreement.Operation != "decide" {
			return "communicate"
		}
		return "manage"
	case "pause", "cancel", "resume", "update_brief", "update_input", "set_dependencies", "request_changes", "accept_delivery", "review_delivery", "inspect_outcome", "transfer":
		return "manage"
	default:
		return ""
	}
}

func (s *conversationCollaborationUseCases) collaborationAccess(ctx context.Context, d sdk.ConversationDelegation, a sdk.ConversationAuthority) (sdk.ConversationCollaborationAccess, error) {
	operations := []string{"view", "receive", "manage", "communicate", "execution_read", "delivery_read", "share"}
	decision, err := s.collaborationAuthorization(ctx, operations, &d, a)
	if err != nil {
		return sdk.ConversationCollaborationAccess{}, err
	}
	return conversationCollaborationAccessFromDecision(decision), nil
}

func (s *conversationCollaborationUseCases) collaborationAccessCollection(ctx context.Context, delegations []sdk.ConversationDelegation, a sdk.ConversationAuthority) ([]sdk.ConversationCollaborationAccess, []error, error) {
	accesses := make([]sdk.ConversationCollaborationAccess, len(delegations))
	items := make([]conversationCollaborationAuthorizationItem, len(delegations))
	operations := []string{"view", "receive", "manage", "communicate", "execution_read", "delivery_read", "share"}
	for index := range delegations {
		items[index] = conversationCollaborationAuthorizationItem{operations: operations, delegation: &delegations[index]}
	}
	decisions, itemErrors, err := s.collaborationAuthorizationCollection(ctx, items, a)
	if err != nil {
		return nil, nil, fmt.Errorf("authorize Conversation collaboration access collection: %w", err)
	}
	for index, decision := range decisions {
		if itemErrors[index] == nil {
			accesses[index] = conversationCollaborationAccessFromDecision(decision)
		}
	}
	return accesses, itemErrors, nil
}

func conversationCollaborationAccessFromDecision(decision sdk.ConversationCollaborationAuthorization) sdk.ConversationCollaborationAccess {
	var out sdk.ConversationCollaborationAccess
	fields := map[string]*bool{"view": &out.View, "receive": &out.Receive, "manage": &out.Manage, "communicate": &out.Communicate, "execution_read": &out.ExecutionRead, "delivery_read": &out.DeliveryRead, "share": &out.Share}
	for _, operation := range decision.Allowed {
		if target, ok := fields[operation]; ok {
			*target = true
		}
	}
	return out
}

// The actual delegation supplies policy facts, including historical assignments.
func (s *conversationCollaborationUseCases) authorizeCollaborationTask(ctx context.Context, task sdk.ConversationTask, operation string, a sdk.ConversationAuthority) error {
	if task.DelegationID == "" {
		return nil
	}
	return s.authorizeCollaborationID(withConversationCollaborationAuthorizationCache(ctx), task.DelegationID, operation, a)
}
func collaborationDenied(err error) bool {
	var coded *sdk.Error
	return errors.As(err, &coded) && coded.Class == "forbidden"
}

// Only service-owned delivery projections introduce this read purpose. It
// never authorizes a direct execution/result endpoint or relaxes owner source
// authorization and private-attachment boundaries.
type conversationDeliverySourceKey struct{}

type conversationRawExecutionSourceKey struct{}

// Set only while the service validates one immutable delivery-history entry.
// It lets source-owned completed receipts retain their independent delivery
// read policy through a raw wrapper without releasing task, message or dispute
// content in an ordinary delegation projection.
type conversationDeliveryHistorySourceKey struct{}

func deliveryHistorySource(ctx context.Context) bool {
	value, _ := ctx.Value(conversationDeliveryHistorySourceKey{}).(bool)
	return value
}

func rawExecutionSource(ctx context.Context) bool {
	value, _ := ctx.Value(conversationRawExecutionSourceKey{}).(bool)
	return value
}

// History messages and task details expose execution-derived text. Keep the
// delivery's independent resource readers, but require raw collaboration data
// permissions throughout that text's provenance. Never share cached decisions
// made under the narrower submitted-result projection.
func (audit *conversationSourceAudit) rawExecutionSourceAudit(ctx context.Context) (context.Context, *conversationSourceAudit) {
	if rawExecutionSource(ctx) {
		return ctx, audit
	}
	child := audit.childSourceAudit()
	return context.WithValue(ctx, conversationRawExecutionSourceKey{}, true), child
}

func deliverySourceContext(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, conversationDeliverySourceKey{}, id)
}
func (audit *conversationSourceAudit) authorizeExecutionSource(ctx context.Context, conversationID string) error {
	scope, _ := ctx.Value(conversationDeliverySourceKey{}).(string)
	if scope != "" && !rawExecutionSource(ctx) {
		repo, err := audit.s.collaborationRepository()
		if err != nil {
			return err
		}
		d, err := repo.ConversationDelegation(ctx, scope, audit.a)
		if err != nil {
			return err
		}
		if d.ConversationID == conversationID {
			return audit.s.authorizeCollaboration(ctx, "delivery_read", &d, audit.a)
		}
	}
	return audit.s.authorizeCollaborationConversation(ctx, conversationID, "execution_read", audit.a)
}

func (audit *conversationSourceAudit) deliveryAudit(ctx context.Context, id string) (context.Context, *conversationSourceAudit) {
	if scope, _ := ctx.Value(conversationDeliverySourceKey{}).(string); scope == id {
		return ctx, audit
	}
	child := audit.childSourceAudit()
	// The completed-proof key separates read purposes as well as ledger and
	// inherited publication boundaries; a delivery cannot authorize raw replay.
	return deliverySourceContext(ctx, id), child
}

func (s *conversationCollaborationUseCases) authorizeCollaborationID(ctx context.Context, id, operation string, a sdk.ConversationAuthority) error {
	load := func() error {
		if err := s.authorize(a); err != nil {
			return err
		}
		repo, err := s.collaborationRepository()
		if err != nil {
			return err
		}
		d, err := repo.ConversationDelegation(ctx, id, a)
		if err != nil {
			return err
		}
		return s.authorizeCollaboration(ctx, operation, &d, a)
	}
	cache, _ := ctx.Value(conversationCollaborationAuthorizationCacheKey{}).(*conversationCollaborationAuthorizationCache)
	if cache == nil {
		return load()
	}
	return cache.authorize(ctx, conversationCollaborationAuthorizationQuery{delegationID: id, operation: operation, authority: a}, load)
}
func peerMessageRequiresCommunication(message sdk.ConversationAgentMessage) bool {
	return message.FromUserID != "" || message.Kind == "message" || message.Kind == "question" || message.Kind == "reply" || message.Kind == "" && message.FromAgentID != ""
}
func (audit *conversationSourceAudit) peerMessage(ctx context.Context, message sdk.ConversationAgentMessage) error {
	if !peerMessageRequiresCommunication(message) {
		return nil
	}
	return audit.collaborationResult(ctx, sdk.ConversationDelegationDetail{ConversationDelegation: sdk.ConversationDelegation{ID: message.DelegationID, FromAgentID: message.FromAgentID, ToAgentID: message.ToAgentID}, Messages: []sdk.ConversationAgentMessage{message}})
}

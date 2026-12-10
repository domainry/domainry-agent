package application

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	persistence "github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-agent/internal/dataaccess"
	enterpriseconversation "github.com/domainry/domainry-agent/internal/enterprise/conversation"
	enterprisememory "github.com/domainry/domainry-agent/internal/enterprise/memory"
	agentharness "github.com/domainry/domainry-agent/internal/harness"
	harnessports "github.com/domainry/domainry-agent/internal/harness/ports"
)

var errConversationRepositoryPortsInvalid = errors.New("Conversation repository ports invalid")

// conversationRepositoryPorts is the immutable, startup-compiled persistence
// boundary used by Conversation application objects. The groups follow
// consistency/ownership boundaries; this is deliberately not another
// repository interface that forces unrelated tables into one implementation.
//
// Type discovery is confined to compileConversationRepositoryPorts. Runtime
// paths read a fixed interface field and a fixed availability bit instead of
// repeatedly asserting optional interfaces on the base repository.
type conversationRepositoryPorts struct {
	base          persistence.ConversationRepository
	core          conversationCoreRepositoryPorts
	execution     conversationExecutionRepositoryPorts
	sources       conversationSourceRepositoryPorts
	collaboration conversationCollaborationRepositoryPorts
	tasks         conversationTaskRepositoryPorts
	content       conversationContentRepositoryPorts
	capabilities  conversationRepositoryCapabilityDescriptor
}

type conversationTaskHarnessRepository interface {
	LaunchConversationTaskWithHarness(context.Context, string, enterpriseconversation.BackgroundRunAdmissionDecider) (persistence.ConversationTaskLaunch, bool, error)
}

type conversationPeerHarnessRepository interface {
	LaunchConversationPeerMessageWithHarness(context.Context, string, *agentsdk.ConversationLifecycleManifest, enterpriseconversation.PeerRunAdmissionDecider) (agentsdk.ConversationRun, bool, error)
}

type conversationCoreRepositoryPorts struct {
	conversations    dataaccess.ConversationRecordBatchReader
	runs             enterpriseconversation.RunRepository
	commits          harnessports.CommitDecisionStore
	preparedEffects  harnessports.PreparedEffectStore
	memoryManagement enterprisememory.ManagementRepository
	capacity         persistence.ConversationCapacityRepository
	deletion         persistence.ConversationDeletionRepository
	history          persistence.ConversationHistoryRepository
	historyMessages  dataaccess.ConversationHistoryMessageBatchReader
	followUps        persistence.ConversationFollowUpEventRepository
	runtimeValidator activeHarnessRuntimeValidator
	interruptions    conversationRunInterruptionRepository
	monitoring       agentMonitoringPersistence
}

type conversationExecutionRepositoryPorts struct {
	execution         persistence.ConversationExecutionRepository
	runProgressBatch  dataaccess.ConversationRunProgressBatchAppender
	code              persistence.ConversationCodeExecutionRepository
	read              persistence.ConversationExecutionReadRepository
	callBatch         dataaccess.ConversationExecutionCallBatchReader
	sharing           persistence.ConversationExecutionSharingRepository
	publicationOwner  persistence.ConversationExecutionPublicationOwnerRepository
	interactions      persistence.ConversationInteractionRepository
	outcomes          persistence.ConversationOutcomeInspectionRepository
	confirmationBatch conversationConfirmationBatchVerifier
	toolConfirmations conversationToolConfirmationBatchReader
	toolRejections    conversationToolRejectionRepository
	history           conversationExecutionHistoryRepository
	snapshot          conversationExecutionSnapshotRepository
	inputAdmission    conversationInputAdmissionRepository
	inputInvalidation conversationInputInvalidationRepository
}

type conversationSourceRepositoryPorts struct {
	sources        persistence.ConversationSourceRepository
	authorities    persistence.ConversationSourceAuthorityRepository
	releases       persistence.ConversationSourceReleaseRepository
	releaseBatch   dataaccess.ConversationSourceReleaseBatchReader
	results        persistence.ConversationResultRepository
	contracts      persistence.ConversationContractPublicationRepository
	provenance     persistence.ConversationProvenanceRepository
	snapshotBatch  dataaccess.ConversationSourceSnapshotBatchReader
	authorityBatch dataaccess.ConversationSourceAuthorityBatchReader
	contractBatch  dataaccess.ConversationContractPublicationBatchReader
}

type conversationCollaborationRepositoryPorts struct {
	collaboration          persistence.ConversationCollaborationRepository
	delegations            dataaccess.ConversationDelegationBatchReader
	delegationExecution    persistence.ConversationDelegationExecutionRepository
	delegationParticipants persistence.ConversationDelegationParticipantRepository
	delegationTransfers    persistence.ConversationDelegationTransferRepository
	agentDiscovery         persistence.ConversationAgentDiscoveryRepository
	agentAncestry          persistence.ConversationAgentAncestryRepository
	deliveryVerification   persistence.ConversationDeliveryVerificationRepository
	deliveryPublication    persistence.ConversationDeliveryPublicationRepository
	disagreements          persistence.ConversationDisagreementRepository
	externalAgents         persistence.ConversationExternalAgentRepository
	peerHarness            conversationPeerHarnessRepository
}

type conversationTaskRepositoryPorts struct {
	mutations       persistence.ConversationTaskMutationRepository
	workers         persistence.ConversationTaskWorkerRepository
	reads           persistence.ConversationTaskReadRepository
	readBatch       dataaccess.ConversationTaskBatchReader
	controls        persistence.ConversationTaskControlRepository
	completions     persistence.ConversationTaskCompletionRepository
	completionReads dataaccess.ConversationTaskCompletionBatchReader
	agreements      persistence.ConversationTaskAgreementRepository
	plans           persistence.ConversationTaskPlanRepository
	scheduled       persistence.ScheduledConversationTaskMutationRepository
	businessEvents  persistence.BusinessEventConversationTaskMutationRepository
	workBudget      conversationWorkBudgetReader
	workAccounting  conversationWorkAccountingReader
	workBatch       dataaccess.ConversationTaskWorkBatchReader
	harness         conversationTaskHarnessRepository
}

type conversationContentRepositoryPorts struct {
	artifacts               persistence.ConversationArtifactRepository
	taskArtifacts           dataaccess.ConversationTaskArtifactBatchReader
	artifactRecords         dataaccess.ConversationArtifactRecordBatchReader
	artifactMutations       persistence.ConversationArtifactMutationRepository
	attachments             persistence.ConversationAttachmentRepository
	forks                   persistence.ConversationForkRepository
	improvements            persistence.ConversationImprovementRepository
	personalMutations       persistence.ConversationPersonalMutationRepository
	memory                  enterprisememory.PersonalRepository
	memorySources           enterprisememory.SourceBatchReader
	memoryCandidateRecovery persistence.ConversationMemoryCandidateRecoveryRepository
	memoryEvidence          persistence.ConversationMemoryEvidenceRepository
}

type conversationRepositoryCapabilityDescriptor struct {
	names  []string
	digest agentharness.Digest
}

func (d conversationRepositoryCapabilityDescriptor) Digest() agentharness.Digest {
	return d.digest
}

func (d conversationRepositoryCapabilityDescriptor) Names() []string {
	return append([]string(nil), d.names...)
}

func compileConversationRepositoryPorts(repo persistence.ConversationRepository, requireCore bool) (*conversationRepositoryPorts, error) {
	if !conversationRepositoryPortPresent(repo) {
		return nil, errors.Join(errConversationRepositoryPortsInvalid, fmt.Errorf("base Conversation repository is required"))
	}
	ports := &conversationRepositoryPorts{base: repo}
	ports.core = conversationCoreRepositoryPorts{
		conversations:    conversationRepositoryPort[dataaccess.ConversationRecordBatchReader](repo),
		runs:             conversationRepositoryPort[enterpriseconversation.RunRepository](repo),
		commits:          conversationRepositoryPort[harnessports.CommitDecisionStore](repo),
		preparedEffects:  conversationRepositoryPort[harnessports.PreparedEffectStore](repo),
		memoryManagement: conversationRepositoryPort[enterprisememory.ManagementRepository](repo),
		capacity:         conversationRepositoryPort[persistence.ConversationCapacityRepository](repo),
		deletion:         conversationRepositoryPort[persistence.ConversationDeletionRepository](repo),
		history:          conversationRepositoryPort[persistence.ConversationHistoryRepository](repo),
		historyMessages:  conversationRepositoryPort[dataaccess.ConversationHistoryMessageBatchReader](repo),
		followUps:        conversationRepositoryPort[persistence.ConversationFollowUpEventRepository](repo),
		runtimeValidator: conversationRepositoryPort[activeHarnessRuntimeValidator](repo),
		interruptions:    conversationRepositoryPort[conversationRunInterruptionRepository](repo),
		monitoring:       conversationRepositoryPort[agentMonitoringPersistence](repo),
	}
	ports.execution = conversationExecutionRepositoryPorts{
		execution:         conversationRepositoryPort[persistence.ConversationExecutionRepository](repo),
		runProgressBatch:  conversationRepositoryPort[dataaccess.ConversationRunProgressBatchAppender](repo),
		code:              conversationRepositoryPort[persistence.ConversationCodeExecutionRepository](repo),
		read:              conversationRepositoryPort[persistence.ConversationExecutionReadRepository](repo),
		callBatch:         conversationRepositoryPort[dataaccess.ConversationExecutionCallBatchReader](repo),
		sharing:           conversationRepositoryPort[persistence.ConversationExecutionSharingRepository](repo),
		publicationOwner:  conversationRepositoryPort[persistence.ConversationExecutionPublicationOwnerRepository](repo),
		interactions:      conversationRepositoryPort[persistence.ConversationInteractionRepository](repo),
		outcomes:          conversationRepositoryPort[persistence.ConversationOutcomeInspectionRepository](repo),
		confirmationBatch: conversationRepositoryPort[conversationConfirmationBatchVerifier](repo),
		toolConfirmations: conversationRepositoryPort[conversationToolConfirmationBatchReader](repo),
		toolRejections:    conversationRepositoryPort[conversationToolRejectionRepository](repo),
		history:           conversationRepositoryPort[conversationExecutionHistoryRepository](repo),
		snapshot:          conversationRepositoryPort[conversationExecutionSnapshotRepository](repo),
		inputAdmission:    conversationRepositoryPort[conversationInputAdmissionRepository](repo),
		inputInvalidation: conversationRepositoryPort[conversationInputInvalidationRepository](repo),
	}
	ports.sources = conversationSourceRepositoryPorts{
		sources:        conversationRepositoryPort[persistence.ConversationSourceRepository](repo),
		authorities:    conversationRepositoryPort[persistence.ConversationSourceAuthorityRepository](repo),
		releases:       conversationRepositoryPort[persistence.ConversationSourceReleaseRepository](repo),
		releaseBatch:   conversationRepositoryPort[dataaccess.ConversationSourceReleaseBatchReader](repo),
		results:        conversationRepositoryPort[persistence.ConversationResultRepository](repo),
		contracts:      conversationRepositoryPort[persistence.ConversationContractPublicationRepository](repo),
		provenance:     conversationRepositoryPort[persistence.ConversationProvenanceRepository](repo),
		snapshotBatch:  conversationRepositoryPort[dataaccess.ConversationSourceSnapshotBatchReader](repo),
		authorityBatch: conversationRepositoryPort[dataaccess.ConversationSourceAuthorityBatchReader](repo),
		contractBatch:  conversationRepositoryPort[dataaccess.ConversationContractPublicationBatchReader](repo),
	}
	ports.collaboration = conversationCollaborationRepositoryPorts{
		collaboration:          conversationRepositoryPort[persistence.ConversationCollaborationRepository](repo),
		delegations:            conversationRepositoryPort[dataaccess.ConversationDelegationBatchReader](repo),
		delegationExecution:    conversationRepositoryPort[persistence.ConversationDelegationExecutionRepository](repo),
		delegationParticipants: conversationRepositoryPort[persistence.ConversationDelegationParticipantRepository](repo),
		delegationTransfers:    conversationRepositoryPort[persistence.ConversationDelegationTransferRepository](repo),
		agentDiscovery:         conversationRepositoryPort[persistence.ConversationAgentDiscoveryRepository](repo),
		agentAncestry:          conversationRepositoryPort[persistence.ConversationAgentAncestryRepository](repo),
		deliveryVerification:   conversationRepositoryPort[persistence.ConversationDeliveryVerificationRepository](repo),
		deliveryPublication:    conversationRepositoryPort[persistence.ConversationDeliveryPublicationRepository](repo),
		disagreements:          conversationRepositoryPort[persistence.ConversationDisagreementRepository](repo),
		externalAgents:         conversationRepositoryPort[persistence.ConversationExternalAgentRepository](repo),
		peerHarness:            conversationRepositoryPort[conversationPeerHarnessRepository](repo),
	}
	ports.tasks = conversationTaskRepositoryPorts{
		mutations:       conversationRepositoryPort[persistence.ConversationTaskMutationRepository](repo),
		workers:         conversationRepositoryPort[persistence.ConversationTaskWorkerRepository](repo),
		reads:           conversationRepositoryPort[persistence.ConversationTaskReadRepository](repo),
		readBatch:       conversationRepositoryPort[dataaccess.ConversationTaskBatchReader](repo),
		controls:        conversationRepositoryPort[persistence.ConversationTaskControlRepository](repo),
		completions:     conversationRepositoryPort[persistence.ConversationTaskCompletionRepository](repo),
		completionReads: conversationRepositoryPort[dataaccess.ConversationTaskCompletionBatchReader](repo),
		agreements:      conversationRepositoryPort[persistence.ConversationTaskAgreementRepository](repo),
		plans:           conversationRepositoryPort[persistence.ConversationTaskPlanRepository](repo),
		scheduled:       conversationRepositoryPort[persistence.ScheduledConversationTaskMutationRepository](repo),
		businessEvents:  conversationRepositoryPort[persistence.BusinessEventConversationTaskMutationRepository](repo),
		workBudget:      conversationRepositoryPort[conversationWorkBudgetReader](repo),
		workAccounting:  conversationRepositoryPort[conversationWorkAccountingReader](repo),
		workBatch:       conversationRepositoryPort[dataaccess.ConversationTaskWorkBatchReader](repo),
		harness:         conversationRepositoryPort[conversationTaskHarnessRepository](repo),
	}
	ports.content = conversationContentRepositoryPorts{
		artifacts:               conversationRepositoryPort[persistence.ConversationArtifactRepository](repo),
		taskArtifacts:           conversationRepositoryPort[dataaccess.ConversationTaskArtifactBatchReader](repo),
		artifactRecords:         conversationRepositoryPort[dataaccess.ConversationArtifactRecordBatchReader](repo),
		artifactMutations:       conversationRepositoryPort[persistence.ConversationArtifactMutationRepository](repo),
		attachments:             conversationRepositoryPort[persistence.ConversationAttachmentRepository](repo),
		forks:                   conversationRepositoryPort[persistence.ConversationForkRepository](repo),
		improvements:            conversationRepositoryPort[persistence.ConversationImprovementRepository](repo),
		personalMutations:       conversationRepositoryPort[persistence.ConversationPersonalMutationRepository](repo),
		memory:                  conversationRepositoryPort[enterprisememory.PersonalRepository](repo),
		memorySources:           conversationRepositoryPort[enterprisememory.SourceBatchReader](repo),
		memoryCandidateRecovery: conversationRepositoryPort[persistence.ConversationMemoryCandidateRecoveryRepository](repo),
		memoryEvidence:          conversationRepositoryPort[persistence.ConversationMemoryEvidenceRepository](repo),
	}

	diagnostics := make([]error, 0, 6)
	if requireCore {
		for _, required := range []struct {
			name  string
			value any
		}{
			{"run:v1", ports.core.runs},
			{"commit-decision:v1", ports.core.commits},
			{"prepared-effect-batch:v1", ports.core.preparedEffects},
			{"memory-management:v1", ports.core.memoryManagement},
		} {
			if !conversationRepositoryPortPresent(required.value) {
				diagnostics = append(diagnostics, fmt.Errorf("required capability %s is missing", required.name))
			}
		}
		if ports.sources.sources != nil && (ports.sources.snapshotBatch == nil || ports.sources.authorityBatch == nil) {
			diagnostics = append(diagnostics, fmt.Errorf("source:v1 requires source-snapshot-batch:v1 and source-authority-batch:v1"))
		}
		if ports.core.conversations == nil {
			diagnostics = append(diagnostics, fmt.Errorf("conversation-base:v1 requires conversation-record-batch:v1"))
		}
		if ports.execution.runProgressBatch == nil {
			diagnostics = append(diagnostics, fmt.Errorf("required capability run-progress-batch:v1 is missing"))
		}
		if ports.core.history != nil && ports.core.historyMessages == nil {
			diagnostics = append(diagnostics, fmt.Errorf("history:v1 requires history-message-batch:v1"))
		}
		if ports.sources.releases != nil && ports.sources.releaseBatch == nil {
			diagnostics = append(diagnostics, fmt.Errorf("source-release:v1 requires source-release-batch:v1"))
		}
		if ports.sources.contracts != nil && ports.sources.contractBatch == nil {
			diagnostics = append(diagnostics, fmt.Errorf("contract-publication:v1 requires contract-publication-batch:v1"))
		}
		if ports.execution.execution != nil && ports.execution.history == nil {
			diagnostics = append(diagnostics, fmt.Errorf("execution:v1 requires execution-history:v1"))
		}
		if ports.execution.read != nil && ports.execution.callBatch == nil {
			diagnostics = append(diagnostics, fmt.Errorf("execution-read:v1 requires execution-call-batch:v1"))
		}
		if ports.content.artifacts != nil && ports.content.artifactRecords == nil {
			diagnostics = append(diagnostics, fmt.Errorf("artifact:v1 requires artifact-record-batch:v1"))
		}
		if ports.content.artifacts != nil && ports.tasks.reads != nil && ports.content.taskArtifacts == nil {
			diagnostics = append(diagnostics, fmt.Errorf("artifact:v1 plus task-read:v1 requires task-artifact-batch:v1"))
		}
		if ports.tasks.workers != nil && ports.tasks.harness == nil {
			diagnostics = append(diagnostics, fmt.Errorf("task-worker:v1 requires task-harness-admission:v1"))
		}
		if ports.tasks.reads != nil && ports.tasks.readBatch == nil {
			diagnostics = append(diagnostics, fmt.Errorf("task-read:v1 requires task-read-batch:v1"))
		}
		if ports.tasks.completions != nil && ports.tasks.completionReads == nil {
			diagnostics = append(diagnostics, fmt.Errorf("task-completion:v1 requires task-completion-read-batch:v1"))
		}
		if ports.tasks.workAccounting != nil && ports.tasks.workBatch == nil {
			diagnostics = append(diagnostics, fmt.Errorf("work-accounting:v1 requires task-work-batch:v1"))
		}
		if ports.collaboration.collaboration != nil && ports.collaboration.peerHarness == nil {
			diagnostics = append(diagnostics, fmt.Errorf("collaboration:v1 requires peer-harness-admission:v1"))
		}
		if ports.collaboration.collaboration != nil && ports.collaboration.delegations == nil {
			diagnostics = append(diagnostics, fmt.Errorf("collaboration:v1 requires delegation-read-batch:v1"))
		}
	}
	if len(diagnostics) != 0 {
		return nil, errors.Join(append([]error{errConversationRepositoryPortsInvalid}, diagnostics...)...)
	}
	ports.capabilities = compileConversationRepositoryCapabilityDescriptor(ports)
	return ports, nil
}

func compileConversationRepositoryCapabilityDescriptor(ports *conversationRepositoryPorts) conversationRepositoryCapabilityDescriptor {
	values := []struct {
		name  string
		value any
	}{
		{"agent-ancestry:v1", ports.collaboration.agentAncestry}, {"agent-discovery:v1", ports.collaboration.agentDiscovery},
		{"artifact-mutation:v1", ports.content.artifactMutations}, {"artifact-record-batch:v1", ports.content.artifactRecords}, {"artifact:v1", ports.content.artifacts}, {"attachment:v1", ports.content.attachments}, {"task-artifact-batch:v1", ports.content.taskArtifacts},
		{"business-event-task:v1", ports.tasks.businessEvents}, {"capacity:v1", ports.core.capacity}, {"code-execution:v1", ports.execution.code}, {"conversation-record-batch:v1", ports.core.conversations},
		{"collaboration:v1", ports.collaboration.collaboration}, {"commit-decision:v1", ports.core.commits}, {"confirmation-batch:v1", ports.execution.confirmationBatch},
		{"contract-publication-batch:v1", ports.sources.contractBatch}, {"contract-publication:v1", ports.sources.contracts},
		{"delegation-execution:v1", ports.collaboration.delegationExecution}, {"delegation-participant:v1", ports.collaboration.delegationParticipants}, {"delegation-read-batch:v1", ports.collaboration.delegations}, {"delegation-transfer:v1", ports.collaboration.delegationTransfers},
		{"deletion:v1", ports.core.deletion}, {"delivery-publication:v1", ports.collaboration.deliveryPublication}, {"delivery-verification:v1", ports.collaboration.deliveryVerification},
		{"disagreement:v1", ports.collaboration.disagreements}, {"execution-call-batch:v1", ports.execution.callBatch}, {"execution-history:v1", ports.execution.history}, {"execution-publication-owner:v1", ports.execution.publicationOwner},
		{"execution-read:v1", ports.execution.read}, {"execution-sharing:v1", ports.execution.sharing}, {"execution-snapshot:v1", ports.execution.snapshot}, {"execution:v1", ports.execution.execution}, {"run-progress-batch:v1", ports.execution.runProgressBatch},
		{"external-agent:v1", ports.collaboration.externalAgents}, {"follow-up:v1", ports.core.followUps}, {"fork:v1", ports.content.forks}, {"history-message-batch:v1", ports.core.historyMessages}, {"history:v1", ports.core.history},
		{"improvement:v1", ports.content.improvements}, {"input-admission:v1", ports.execution.inputAdmission}, {"input-invalidation:v1", ports.execution.inputInvalidation},
		{"interaction:v1", ports.execution.interactions}, {"memory-candidate-recovery:v1", ports.content.memoryCandidateRecovery}, {"memory-evidence:v1", ports.content.memoryEvidence},
		{"memory-management:v1", ports.core.memoryManagement}, {"memory-personal:v1", ports.content.memory}, {"memory-source-batch:v1", ports.content.memorySources},
		{"monitoring:v1", ports.core.monitoring}, {"outcome-inspection:v1", ports.execution.outcomes}, {"peer-harness-admission:v1", ports.collaboration.peerHarness}, {"personal-mutation:v1", ports.content.personalMutations},
		{"prepared-effect-batch:v1", ports.core.preparedEffects}, {"provenance:v1", ports.sources.provenance}, {"result:v1", ports.sources.results}, {"run-interruption:v1", ports.core.interruptions},
		{"run-runtime-validation:v1", ports.core.runtimeValidator}, {"run:v1", ports.core.runs}, {"scheduled-task:v1", ports.tasks.scheduled},
		{"source-authority-batch:v1", ports.sources.authorityBatch}, {"source-authority:v1", ports.sources.authorities}, {"source-release-batch:v1", ports.sources.releaseBatch}, {"source-release:v1", ports.sources.releases}, {"source-snapshot-batch:v1", ports.sources.snapshotBatch}, {"source:v1", ports.sources.sources},
		{"task-agreement:v1", ports.tasks.agreements}, {"task-completion-read-batch:v1", ports.tasks.completionReads}, {"task-completion:v1", ports.tasks.completions}, {"task-control:v1", ports.tasks.controls}, {"task-harness-admission:v1", ports.tasks.harness}, {"task-mutation:v1", ports.tasks.mutations}, {"task-plan:v1", ports.tasks.plans}, {"task-read-batch:v1", ports.tasks.readBatch}, {"task-read:v1", ports.tasks.reads}, {"task-worker:v1", ports.tasks.workers},
		{"tool-confirmation-batch:v1", ports.execution.toolConfirmations}, {"tool-rejection-batch:v1", ports.execution.toolRejections}, {"work-accounting:v1", ports.tasks.workAccounting}, {"work-budget:v1", ports.tasks.workBudget}, {"task-work-batch:v1", ports.tasks.workBatch},
	}
	names := make([]string, 0, len(values)+1)
	names = append(names, "conversation-base:v1")
	for _, value := range values {
		if conversationRepositoryPortPresent(value.value) {
			names = append(names, value.name)
		}
	}
	sort.Strings(names)
	return conversationRepositoryCapabilityDescriptor{names: names, digest: agentharness.NewDigest([]byte(strings.Join(names, "\n")))}
}

func conversationRepositoryPort[T any](repo any) T {
	value, _ := repo.(T)
	if !conversationRepositoryPortPresent(value) {
		var zero T
		return zero
	}
	return value
}

func conversationRepositoryPortPresent(value any) bool {
	if value == nil {
		return false
	}
	ref := reflect.ValueOf(value)
	switch ref.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return !ref.IsNil()
	default:
		return true
	}
}

// repositoryCapabilities is a test-construction safety net for package-local
// focused tests that instantiate a facade directly and sometimes replace its
// fake repository between assertions. Production composition freezes the
// compiled object in NewConversationService before any worker can start, so
// deployed paths take the first branch and perform no capability discovery.
func (s *ConversationService) repositoryCapabilities() *conversationRepositoryPorts {
	if s == nil {
		return &conversationRepositoryPorts{}
	}
	if s.repositoryPortsFrozen && s.repositoryPorts != nil {
		return s.repositoryPorts
	}
	if s.repo == nil {
		return &conversationRepositoryPorts{}
	}
	ports, err := compileConversationRepositoryPorts(s.repo, false)
	if err != nil {
		return &conversationRepositoryPorts{}
	}
	return ports
}

func (s *ConversationService) ConversationRepositoryCapabilityDigest() agentharness.Digest {
	if s == nil || s.repositoryPorts == nil {
		return ""
	}
	return s.repositoryPorts.capabilities.Digest()
}

func (s *ConversationService) conversationRepositoryCapabilityNames() []string {
	if s == nil || s.repositoryPorts == nil {
		return nil
	}
	return s.repositoryPorts.capabilities.Names()
}

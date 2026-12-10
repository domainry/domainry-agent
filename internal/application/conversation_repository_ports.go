package application

import (
	"context"
	"errors"
	"fmt"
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

// ConversationRepositorySet is the complete production persistence contract.
// Composition must provide one implementation that satisfies this method set
// at compile time; the application does not discover optional capabilities by
// type assertion during startup or on a request path.
type ConversationRepositorySet interface {
	persistence.ConversationRepository
	dataaccess.ConversationRecordBatchReader
	enterpriseconversation.RunRepository
	harnessports.CommitDecisionStore
	harnessports.PreparedEffectStore
	enterprisememory.ManagementRepository
	persistence.ConversationCapacityRepository
	persistence.ConversationDeletionRepository
	persistence.ConversationHistoryRepository
	dataaccess.ConversationHistoryMessageBatchReader
	persistence.ConversationFollowUpEventRepository
	activeHarnessRuntimeValidator
	conversationRunInterruptionRepository
	agentMonitoringPersistence
	persistence.ConversationExecutionRepository
	dataaccess.ConversationRunProgressBatchAppender
	persistence.ConversationCodeExecutionRepository
	persistence.ConversationExecutionReadRepository
	dataaccess.ConversationExecutionCallBatchReader
	persistence.ConversationExecutionSharingRepository
	persistence.ConversationExecutionPublicationOwnerRepository
	persistence.ConversationInteractionRepository
	persistence.ConversationOutcomeInspectionRepository
	conversationConfirmationBatchVerifier
	conversationToolConfirmationBatchReader
	conversationToolRejectionRepository
	conversationExecutionHistoryRepository
	conversationExecutionSnapshotRepository
	conversationInputAdmissionRepository
	conversationInputInvalidationRepository
	persistence.ConversationSourceRepository
	persistence.ConversationSourceAuthorityRepository
	persistence.ConversationSourceReleaseRepository
	dataaccess.ConversationSourceReleaseBatchReader
	persistence.ConversationResultRepository
	persistence.ConversationContractPublicationRepository
	persistence.ConversationProvenanceRepository
	dataaccess.ConversationSourceSnapshotBatchReader
	dataaccess.ConversationSourceAuthorityBatchReader
	dataaccess.ConversationContractPublicationBatchReader
	persistence.ConversationCollaborationRepository
	dataaccess.ConversationDelegationBatchReader
	persistence.ConversationDelegationExecutionRepository
	persistence.ConversationDelegationParticipantRepository
	persistence.ConversationDelegationTransferRepository
	persistence.ConversationAgentDiscoveryRepository
	persistence.ConversationAgentAncestryRepository
	persistence.ConversationDeliveryVerificationRepository
	persistence.ConversationDeliveryPublicationRepository
	persistence.ConversationDisagreementRepository
	persistence.ConversationExternalAgentRepository
	conversationPeerHarnessRepository
	persistence.ConversationTaskMutationRepository
	persistence.ConversationTaskWorkerRepository
	persistence.ConversationTaskReadRepository
	dataaccess.ConversationTaskBatchReader
	persistence.ConversationTaskControlRepository
	persistence.ConversationTaskCompletionRepository
	dataaccess.ConversationTaskCompletionBatchReader
	persistence.ConversationTaskAgreementRepository
	persistence.ConversationTaskPlanRepository
	persistence.ScheduledConversationTaskMutationRepository
	persistence.BusinessEventConversationTaskMutationRepository
	conversationWorkBudgetReader
	conversationWorkAccountingReader
	dataaccess.ConversationTaskWorkBatchReader
	conversationTaskHarnessRepository
	persistence.ConversationArtifactRepository
	dataaccess.ConversationTaskArtifactBatchReader
	dataaccess.ConversationArtifactRecordBatchReader
	persistence.ConversationArtifactMutationRepository
	persistence.ConversationAttachmentRepository
	persistence.ConversationForkRepository
	persistence.ConversationImprovementRepository
	persistence.ConversationPersonalMutationRepository
	enterprisememory.PersonalRepository
	enterprisememory.SourceBatchReader
	persistence.ConversationMemoryCandidateRecoveryRepository
	persistence.ConversationMemoryEvidenceRepository
}

// conversationRepositoryPorts is the immutable, startup-compiled persistence
// boundary used by Conversation application objects. The groups follow
// consistency/ownership boundaries; this is deliberately not another
// repository interface that forces unrelated tables into one implementation.
//
// Production composition supplies a compile-time ConversationRepositorySet.
// Runtime paths read fixed interface fields and never assert capabilities.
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

func compileConversationRepositoryPorts(repo ConversationRepositorySet) (*conversationRepositoryPorts, error) {
	if repo == nil {
		return nil, errors.Join(errConversationRepositoryPortsInvalid, fmt.Errorf("base Conversation repository is required"))
	}
	ports := &conversationRepositoryPorts{base: repo}
	ports.core = conversationCoreRepositoryPorts{
		conversations: repo, runs: repo, commits: repo, preparedEffects: repo, memoryManagement: repo,
		capacity: repo, deletion: repo, history: repo, historyMessages: repo, followUps: repo,
		runtimeValidator: repo, interruptions: repo, monitoring: repo,
	}
	ports.execution = conversationExecutionRepositoryPorts{
		execution: repo, runProgressBatch: repo, code: repo, read: repo, callBatch: repo, sharing: repo,
		publicationOwner: repo, interactions: repo, outcomes: repo, confirmationBatch: repo,
		toolConfirmations: repo, toolRejections: repo, history: repo, snapshot: repo,
		inputAdmission: repo, inputInvalidation: repo,
	}
	ports.sources = conversationSourceRepositoryPorts{
		sources: repo, authorities: repo, releases: repo, releaseBatch: repo, results: repo,
		contracts: repo, provenance: repo, snapshotBatch: repo, authorityBatch: repo, contractBatch: repo,
	}
	ports.collaboration = conversationCollaborationRepositoryPorts{
		collaboration: repo, delegations: repo, delegationExecution: repo, delegationParticipants: repo,
		delegationTransfers: repo, agentDiscovery: repo, agentAncestry: repo, deliveryVerification: repo,
		deliveryPublication: repo, disagreements: repo, externalAgents: repo, peerHarness: repo,
	}
	ports.tasks = conversationTaskRepositoryPorts{
		mutations: repo, workers: repo, reads: repo, readBatch: repo, controls: repo, completions: repo,
		completionReads: repo, agreements: repo, plans: repo, scheduled: repo, businessEvents: repo,
		workBudget: repo, workAccounting: repo, workBatch: repo, harness: repo,
	}
	ports.content = conversationContentRepositoryPorts{
		artifacts: repo, taskArtifacts: repo, artifactRecords: repo, artifactMutations: repo,
		attachments: repo, forks: repo, improvements: repo, personalMutations: repo, memory: repo,
		memorySources: repo, memoryCandidateRecovery: repo, memoryEvidence: repo,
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

func conversationRepositoryPortPresent(value any) bool { return value != nil }

// repositoryCapabilities returns the immutable compile-time repository set.
// Production and request paths never discover capabilities dynamically.
func (s *ConversationService) repositoryCapabilities() *conversationRepositoryPorts {
	if s == nil || s.repositoryPorts == nil {
		return &conversationRepositoryPorts{}
	}
	return s.repositoryPorts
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

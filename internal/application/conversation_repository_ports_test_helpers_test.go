package application

import (
	persistence "github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-agent/internal/dataaccess"
	enterpriseconversation "github.com/domainry/domainry-agent/internal/enterprise/conversation"
	enterprisememory "github.com/domainry/domainry-agent/internal/enterprise/memory"
	harnessports "github.com/domainry/domainry-agent/internal/harness/ports"
)

// compileConversationRepositoryPortsForTest supports focused unit fakes that
// intentionally implement only the capability under test. Production never
// calls this dynamic adapter: its constructor requires ConversationRepositorySet.
func compileConversationRepositoryPortsForTest(repo persistence.ConversationRepository) *conversationRepositoryPorts {
	ports := &conversationRepositoryPorts{base: repo}
	ports.core = conversationCoreRepositoryPorts{
		conversations:    repositoryTestPort[dataaccess.ConversationRecordBatchReader](repo),
		runs:             repositoryTestPort[enterpriseconversation.RunRepository](repo),
		commits:          repositoryTestPort[harnessports.CommitDecisionStore](repo),
		preparedEffects:  repositoryTestPort[harnessports.PreparedEffectStore](repo),
		memoryManagement: repositoryTestPort[enterprisememory.ManagementRepository](repo),
		capacity:         repositoryTestPort[persistence.ConversationCapacityRepository](repo),
		deletion:         repositoryTestPort[persistence.ConversationDeletionRepository](repo),
		history:          repositoryTestPort[persistence.ConversationHistoryRepository](repo),
		historyMessages:  repositoryTestPort[dataaccess.ConversationHistoryMessageBatchReader](repo),
		followUps:        repositoryTestPort[persistence.ConversationFollowUpEventRepository](repo),
		runtimeValidator: repositoryTestPort[activeHarnessRuntimeValidator](repo),
		interruptions:    repositoryTestPort[conversationRunInterruptionRepository](repo),
		monitoring:       repositoryTestPort[agentMonitoringPersistence](repo),
	}
	ports.execution = conversationExecutionRepositoryPorts{
		execution:         repositoryTestPort[persistence.ConversationExecutionRepository](repo),
		runProgressBatch:  repositoryTestPort[dataaccess.ConversationRunProgressBatchAppender](repo),
		code:              repositoryTestPort[persistence.ConversationCodeExecutionRepository](repo),
		read:              repositoryTestPort[persistence.ConversationExecutionReadRepository](repo),
		callBatch:         repositoryTestPort[dataaccess.ConversationExecutionCallBatchReader](repo),
		sharing:           repositoryTestPort[persistence.ConversationExecutionSharingRepository](repo),
		publicationOwner:  repositoryTestPort[persistence.ConversationExecutionPublicationOwnerRepository](repo),
		interactions:      repositoryTestPort[persistence.ConversationInteractionRepository](repo),
		outcomes:          repositoryTestPort[persistence.ConversationOutcomeInspectionRepository](repo),
		confirmationBatch: repositoryTestPort[conversationConfirmationBatchVerifier](repo),
		toolConfirmations: repositoryTestPort[conversationToolConfirmationBatchReader](repo),
		toolRejections:    repositoryTestPort[conversationToolRejectionRepository](repo),
		history:           repositoryTestPort[conversationExecutionHistoryRepository](repo),
		snapshot:          repositoryTestPort[conversationExecutionSnapshotRepository](repo),
		inputAdmission:    repositoryTestPort[conversationInputAdmissionRepository](repo),
		inputInvalidation: repositoryTestPort[conversationInputInvalidationRepository](repo),
	}
	ports.sources = conversationSourceRepositoryPorts{
		sources:        repositoryTestPort[persistence.ConversationSourceRepository](repo),
		authorities:    repositoryTestPort[persistence.ConversationSourceAuthorityRepository](repo),
		releases:       repositoryTestPort[persistence.ConversationSourceReleaseRepository](repo),
		releaseBatch:   repositoryTestPort[dataaccess.ConversationSourceReleaseBatchReader](repo),
		results:        repositoryTestPort[persistence.ConversationResultRepository](repo),
		contracts:      repositoryTestPort[persistence.ConversationContractPublicationRepository](repo),
		provenance:     repositoryTestPort[persistence.ConversationProvenanceRepository](repo),
		snapshotBatch:  repositoryTestPort[dataaccess.ConversationSourceSnapshotBatchReader](repo),
		authorityBatch: repositoryTestPort[dataaccess.ConversationSourceAuthorityBatchReader](repo),
		contractBatch:  repositoryTestPort[dataaccess.ConversationContractPublicationBatchReader](repo),
	}
	ports.collaboration = conversationCollaborationRepositoryPorts{
		collaboration:          repositoryTestPort[persistence.ConversationCollaborationRepository](repo),
		delegations:            repositoryTestPort[dataaccess.ConversationDelegationBatchReader](repo),
		delegationExecution:    repositoryTestPort[persistence.ConversationDelegationExecutionRepository](repo),
		delegationParticipants: repositoryTestPort[persistence.ConversationDelegationParticipantRepository](repo),
		delegationTransfers:    repositoryTestPort[persistence.ConversationDelegationTransferRepository](repo),
		agentDiscovery:         repositoryTestPort[persistence.ConversationAgentDiscoveryRepository](repo),
		agentAncestry:          repositoryTestPort[persistence.ConversationAgentAncestryRepository](repo),
		deliveryVerification:   repositoryTestPort[persistence.ConversationDeliveryVerificationRepository](repo),
		deliveryPublication:    repositoryTestPort[persistence.ConversationDeliveryPublicationRepository](repo),
		disagreements:          repositoryTestPort[persistence.ConversationDisagreementRepository](repo),
		externalAgents:         repositoryTestPort[persistence.ConversationExternalAgentRepository](repo),
		peerHarness:            repositoryTestPort[conversationPeerHarnessRepository](repo),
	}
	ports.tasks = conversationTaskRepositoryPorts{
		mutations:       repositoryTestPort[persistence.ConversationTaskMutationRepository](repo),
		workers:         repositoryTestPort[persistence.ConversationTaskWorkerRepository](repo),
		reads:           repositoryTestPort[persistence.ConversationTaskReadRepository](repo),
		readBatch:       repositoryTestPort[dataaccess.ConversationTaskBatchReader](repo),
		controls:        repositoryTestPort[persistence.ConversationTaskControlRepository](repo),
		completions:     repositoryTestPort[persistence.ConversationTaskCompletionRepository](repo),
		completionReads: repositoryTestPort[dataaccess.ConversationTaskCompletionBatchReader](repo),
		agreements:      repositoryTestPort[persistence.ConversationTaskAgreementRepository](repo),
		plans:           repositoryTestPort[persistence.ConversationTaskPlanRepository](repo),
		scheduled:       repositoryTestPort[persistence.ScheduledConversationTaskMutationRepository](repo),
		businessEvents:  repositoryTestPort[persistence.BusinessEventConversationTaskMutationRepository](repo),
		workBudget:      repositoryTestPort[conversationWorkBudgetReader](repo),
		workAccounting:  repositoryTestPort[conversationWorkAccountingReader](repo),
		workBatch:       repositoryTestPort[dataaccess.ConversationTaskWorkBatchReader](repo),
		harness:         repositoryTestPort[conversationTaskHarnessRepository](repo),
	}
	ports.content = conversationContentRepositoryPorts{
		artifacts:               repositoryTestPort[persistence.ConversationArtifactRepository](repo),
		taskArtifacts:           repositoryTestPort[dataaccess.ConversationTaskArtifactBatchReader](repo),
		artifactRecords:         repositoryTestPort[dataaccess.ConversationArtifactRecordBatchReader](repo),
		artifactMutations:       repositoryTestPort[persistence.ConversationArtifactMutationRepository](repo),
		attachments:             repositoryTestPort[persistence.ConversationAttachmentRepository](repo),
		forks:                   repositoryTestPort[persistence.ConversationForkRepository](repo),
		improvements:            repositoryTestPort[persistence.ConversationImprovementRepository](repo),
		personalMutations:       repositoryTestPort[persistence.ConversationPersonalMutationRepository](repo),
		memory:                  repositoryTestPort[enterprisememory.PersonalRepository](repo),
		memorySources:           repositoryTestPort[enterprisememory.SourceBatchReader](repo),
		memoryCandidateRecovery: repositoryTestPort[persistence.ConversationMemoryCandidateRecoveryRepository](repo),
		memoryEvidence:          repositoryTestPort[persistence.ConversationMemoryEvidenceRepository](repo),
	}
	ports.capabilities = compileConversationRepositoryCapabilityDescriptor(ports)
	return ports
}

func repositoryTestPort[T any](repo any) T {
	value, _ := repo.(T)
	return value
}

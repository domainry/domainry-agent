package application

// ConversationService is the public API facade and composition owner. The
// domain use-case objects below own behavior by cohesive responsibility while
// embedding the facade only as their already-compiled dependency graph. They
// do not construct dependencies, perform runtime discovery, or expose their
// own mutable registries.
type conversationAgentUseCases struct{ *ConversationService }
type conversationArtifactUseCases struct{ *ConversationService }
type conversationCollaborationUseCases struct{ *ConversationService }
type conversationContentUseCases struct{ *ConversationService }
type conversationContextUseCases struct{ *ConversationService }
type conversationExecutionUseCases struct{ *ConversationService }
type conversationModelUseCases struct{ *ConversationService }
type conversationTaskUseCases struct{ *ConversationService }
type conversationToolUseCases struct{ *ConversationService }

func (service *ConversationService) bindConversationUseCases() *ConversationService {
	if service == nil {
		return nil
	}
	if service.toolProtocols == nil {
		service.toolProtocols = standardConversationToolProtocolRegistry()
	}
	service.conversationAgentUseCases = &conversationAgentUseCases{ConversationService: service}
	service.conversationArtifactUseCases = &conversationArtifactUseCases{ConversationService: service}
	service.conversationCollaborationUseCases = &conversationCollaborationUseCases{ConversationService: service}
	service.conversationContentUseCases = &conversationContentUseCases{ConversationService: service}
	service.conversationContextUseCases = &conversationContextUseCases{ConversationService: service}
	service.conversationExecutionUseCases = &conversationExecutionUseCases{ConversationService: service}
	service.conversationModelUseCases = &conversationModelUseCases{ConversationService: service}
	service.conversationTaskUseCases = &conversationTaskUseCases{ConversationService: service}
	service.conversationToolUseCases = &conversationToolUseCases{ConversationService: service}
	return service
}

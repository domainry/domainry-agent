package application

func bindConversationServiceForTest(service *ConversationService) *ConversationService {
	return service.bindConversationUseCases()
}

package application

import persistence "github.com/domainry/domainry-agent-sdk/persistence"

func bindConversationServiceForTest(service *ConversationService) *ConversationService {
	if service != nil && service.repositoryPorts == nil {
		service.repositoryPorts = compileConversationRepositoryPortsForTest(service.repo)
	}
	return service.bindConversationUseCases()
}

func bindPersonalConversationHostForTest(host *PersonalConversationHost) *PersonalConversationHost {
	if host != nil && host.repositoryPorts == nil {
		host.repositoryPorts = compileConversationRepositoryPortsForTest(host.repo)
	}
	return host
}

func replaceConversationRepositoryForTest(service *ConversationService, repo persistence.ConversationRepository) {
	service.repo = repo
	service.repositoryPorts = compileConversationRepositoryPortsForTest(repo)
}

func conversationRolesForTest(service *ConversationService) *conversationUseCaseRoles {
	return bindConversationServiceForTest(service).conversationAgentUseCases.conversationUseCaseRoles
}

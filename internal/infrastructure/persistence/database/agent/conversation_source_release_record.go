package agent

import (
	"fmt"

	sdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
)

var conversationSourceReleaseColumns = []string{
	"owner_key", "release_id", "producer_key", "delegation_id", "purpose",
	"conversation_id", "run_id", "before_step",
	"producer_runtime_id", "producer_tenant_id", "producer_user_id", "producer_role_key",
	"publisher_present", "publisher_runtime_id", "publisher_tenant_id", "publisher_user_id", "publisher_role_key",
}

type conversationSourceReleaseScanner interface {
	Scan(...any) error
}

func conversationSourceReleaseValues(owner, releaseID string, release persistence.ConversationSourceRelease) []any {
	publisherPresent := release.Publisher != nil
	publisher := sdk.ConversationAuthority{}
	if publisherPresent {
		publisher = *release.Publisher
	}
	return []any{
		owner, releaseID, conversationOwner(release.Producer), release.DelegationID, release.Purpose,
		release.Reference.ConversationID, release.Reference.RunID, release.Reference.BeforeStep,
		release.Producer.RuntimeID, release.Producer.TenantID, release.Producer.UserID, release.Producer.RoleKey,
		publisherPresent, publisher.RuntimeID, publisher.TenantID, publisher.UserID, publisher.RoleKey,
	}
}

func scanConversationSourceRelease(scanner conversationSourceReleaseScanner) (string, string, persistence.ConversationSourceRelease, error) {
	var owner, releaseID, producerKey string
	var release persistence.ConversationSourceRelease
	var producer sdk.ConversationAuthority
	var publisher sdk.ConversationAuthority
	var publisherPresent bool
	err := scanner.Scan(
		&owner, &releaseID, &producerKey, &release.DelegationID, &release.Purpose,
		&release.Reference.ConversationID, &release.Reference.RunID, &release.Reference.BeforeStep,
		&producer.RuntimeID, &producer.TenantID, &producer.UserID, &producer.RoleKey,
		&publisherPresent, &publisher.RuntimeID, &publisher.TenantID, &publisher.UserID, &publisher.RoleKey,
	)
	if err != nil {
		return "", "", release, err
	}
	producer.Known = true
	release.Producer = producer
	if publisherPresent {
		publisher.Known = true
		release.Publisher = &publisher
	} else if publisher.RuntimeID != "" || publisher.TenantID != "" || publisher.UserID != "" || publisher.RoleKey != "" {
		return "", "", release, fmt.Errorf("Conversation Source release %q has publisher projection drift", releaseID)
	}
	if releaseID == "" || producerKey != conversationOwner(producer) || conversationAuthority(producer) != nil ||
		release.DelegationID == "" || release.Purpose == "" || release.Reference.ConversationID == "" || release.Reference.RunID == "" || release.Reference.BeforeStep < 0 ||
		publisherPresent && conversationAuthority(publisher) != nil {
		return "", "", release, fmt.Errorf("Conversation Source release %q has physical projection drift", releaseID)
	}
	return owner, releaseID, release, nil
}

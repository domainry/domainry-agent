package integration_test

import (
	"context"
	"encoding/json"
	"sync/atomic"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	agentmodule "github.com/domainry/domainry-agent/module"
)

func newAgentModuleFactory(options agentmodule.Options) *agentmodule.Factory {
	return agentmodule.NewFactory(options)
}

func mustJSON(value any) []byte {
	raw, _ := json.Marshal(value)
	return raw
}

type executionPauseGate struct{ pause atomic.Bool }

func (gate *executionPauseGate) AuthorizeConversationExecution(ctx context.Context, in agentsdk.ConversationExecutionAuthorizationRequest) (agentsdk.ConversationExecutionAuthorization, error) {
	if in.Stage == "execute" && gate.pause.Load() {
		<-ctx.Done()
		return agentsdk.ConversationExecutionAuthorization{}, ctx.Err()
	}
	return agentsdk.ConversationExecutionAuthorization{Granted: in.Authority == conversationAuthority(), Revision: "integration-pause-gate-v1"}, nil
}

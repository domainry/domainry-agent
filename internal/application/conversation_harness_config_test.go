package application

import (
	"strings"
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

func TestConversationHarnessConfigLoaderCopiesMutableRawConfiguration(t *testing.T) {
	tool := agentsdk.ConversationPlanUpdateTool()
	original := ConversationOptions{
		AgentModels:      map[string]agentsdk.ConversationModel{"named": nil},
		AgentModelPolicy: ConversationModelPolicy{AllowedKeys: []string{"named"}},
		ToolDefinitions:  []agentsdk.ConversationToolDefinition{tool},
		Agent:            &agentsdk.AgentSchema{Key: "agent", Version: "1", Name: "Agent", Instructions: "Act"},
		Skills:           []agentsdk.SkillSchema{{Key: "skill", Version: "1", Name: "Skill", Instructions: "Use it"}},
	}
	loaded, err := newConversationHarnessConfigLoader().Load(original)
	if err != nil {
		t.Fatal(err)
	}
	original.AgentModels["later"] = nil
	original.AgentModelPolicy.AllowedKeys[0] = "mutated"
	original.ToolDefinitions[0].InputSchema[0] = '['
	original.Agent.Key = "mutated"
	original.Skills[0].Key = "mutated"
	if len(loaded.options.AgentModels) != 1 || loaded.options.AgentModelPolicy.AllowedKeys[0] != "named" || loaded.options.ToolDefinitions[0].InputSchema[0] == '[' || loaded.options.Agent.Key != "agent" || loaded.options.Skills[0].Key != "skill" {
		t.Fatalf("raw configuration loader retained caller-owned mutable state: %+v", loaded.options)
	}
}

func TestConversationHarnessConfigCompilerAggregatesStableDiagnostics(t *testing.T) {
	loaded, err := newConversationHarnessConfigLoader().Load(ConversationOptions{
		ReleaseDigest:         "invalid",
		ContextBytes:          1,
		RunPlanningTimeout:    -time.Second,
		InteractionTTL:        -time.Second,
		MaxSteps:              -1,
		MaxQueuedPerUser:      1,
		MaxRunningPerUser:     1,
		MaxQueuedPerTenant: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = newConversationHarnessConfigCompiler().Compile(loaded, false)
	if err == nil {
		t.Fatal("invalid raw configuration compiled")
	}
	for _, path := range []string{"release_digest", "run_planning_timeout", "interaction_ttl", "execution_limits", "runtime_limits", "capacity_limits"} {
		if !strings.Contains(err.Error(), path) {
			t.Errorf("configuration diagnostics omitted %s: %v", path, err)
		}
	}
}

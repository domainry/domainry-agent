package application

import (
	"strings"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/modulehost"
	agentmodel "github.com/domainry/domainry-agent-sdk/state"
)

type taskKnowledgeEvidenceRule struct {
	toolKey            string
	operation          string
	requiredInput      string
	matchDocumentCites bool
}

type taskKnowledgeEvidenceCatalog struct {
	byTool map[string]taskKnowledgeEvidenceRule
}

func newTaskKnowledgeEvidenceCatalog(rules ...taskKnowledgeEvidenceRule) (taskKnowledgeEvidenceCatalog, bool) {
	byTool := make(map[string]taskKnowledgeEvidenceRule, len(rules))
	for _, rule := range rules {
		if strings.TrimSpace(rule.toolKey) == "" || strings.TrimSpace(rule.operation) == "" || strings.TrimSpace(rule.requiredInput) == "" {
			return taskKnowledgeEvidenceCatalog{}, false
		}
		if _, duplicate := byTool[rule.toolKey]; duplicate {
			return taskKnowledgeEvidenceCatalog{}, false
		}
		byTool[rule.toolKey] = rule
	}
	return taskKnowledgeEvidenceCatalog{byTool: byTool}, true
}

func mustTaskKnowledgeEvidenceCatalog(rules ...taskKnowledgeEvidenceRule) taskKnowledgeEvidenceCatalog {
	catalog, ok := newTaskKnowledgeEvidenceCatalog(rules...)
	if !ok {
		panic("invalid Task Knowledge evidence catalog")
	}
	return catalog
}

func (catalog taskKnowledgeEvidenceCatalog) Resolve(toolKey string) (taskKnowledgeEvidenceRule, bool) {
	rule, found := catalog.byTool[strings.TrimSpace(toolKey)]
	return rule, found
}

var standardTaskKnowledgeEvidenceCatalog = mustTaskKnowledgeEvidenceCatalog(
	taskKnowledgeEvidenceRule{toolKey: agentsdk.AgentToolKnowledgeSearch, operation: "search", requiredInput: "query"},
	taskKnowledgeEvidenceRule{toolKey: agentsdk.AgentToolKnowledgeRead, operation: "fetch", requiredInput: "document_id", matchDocumentCites: true},
)

func (rule taskKnowledgeEvidenceRule) ValidateInput(input map[string]any, evidence *agentmodel.AgentTaskKnowledgeEvidence) bool {
	value, _ := input[rule.requiredInput].(string)
	value = strings.TrimSpace(value)
	if value == "" {
		return false
	}
	if !rule.matchDocumentCites {
		return true
	}
	for _, citation := range evidence.Citations {
		if citation.DocumentID != value {
			return false
		}
	}
	return true
}

func taskKnowledgeReceipt(request TaskToolInvocation, result modulehost.TaskToolResult) (*agentmodel.AgentTaskKnowledgeEvidence, error) {
	invalid := func() (*agentmodel.AgentTaskKnowledgeEvidence, error) {
		return nil, unavailable("agent.tool.knowledge_evidence_invalid")
	}
	tool := strings.TrimSpace(request.Tool)
	rule, registered := standardTaskKnowledgeEvidenceCatalog.Resolve(tool)
	if !registered {
		if result.Knowledge != nil {
			return invalid()
		}
		return nil, nil
	}
	e := result.Knowledge
	if result.Tool != tool || result.Status != "executed" || e == nil || e.Validate() != nil || len(request.Input) != 2 {
		return invalid()
	}
	library, _ := request.Input["library_id"].(string)
	if e.LibraryID != strings.TrimSpace(library) {
		return invalid()
	}
	if !rule.ValidateInput(request.Input, e) {
		return invalid()
	}
	if e.Operation != rule.operation {
		return invalid()
	}
	return e.Clone(), nil
}

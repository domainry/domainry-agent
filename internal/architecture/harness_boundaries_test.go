package architecture

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"unicode"

	"golang.org/x/mod/modfile"
)

const agentModulePath = "github.com/domainry/domainry-agent"

var harnessForbiddenImports = []string{
	agentModulePath + "/internal/enterprise",
	agentModulePath + "/internal/application",
	agentModulePath + "/internal/adapters",
	agentModulePath + "/internal/assembly",
	agentModulePath + "/internal/transport",
	agentModulePath + "/internal/infrastructure",
	agentModulePath + "/module",
}

var enterpriseForbiddenImports = []string{
	agentModulePath + "/internal/adapters",
	agentModulePath + "/internal/infrastructure",
	agentModulePath + "/internal/transport",
	agentModulePath + "/internal/assembly",
	agentModulePath + "/internal/harness/kernel",
	agentModulePath + "/internal/harness/runtime",
	agentModulePath + "/internal/harness/scheduler",
	agentModulePath + "/internal/harness/replay",
}

var kernelForbiddenImports = map[string]bool{
	"context":                true,
	"crypto/rand":            true,
	"database/sql":           true,
	"math/rand":              true,
	"math/rand/v2":           true,
	"net":                    true,
	"net/http":               true,
	"os":                     true,
	"sync":                   true,
	"sync/atomic":            true,
	"github.com/google/uuid": true,
}

var kernelForbiddenLiterals = map[string]bool{
	"ask_user": true, "execution_read": true, "run_code": true,
	"skill_load": true, "tool_result_read": true,
}

type ownershipLayer string

const (
	ownershipHarness    ownershipLayer = "harness"
	ownershipEnterprise ownershipLayer = "enterprise"
)

// capabilityOwnershipRules turns the ownership table in the Harness design
// document into executable declaration boundaries. Import rules alone cannot
// detect a layer re-implementing a responsibility without importing its owner.
// Patterns are word sequences, not substrings, so Projection does not match
// Project and RunModeTask can remain a generic Harness value.
type capabilityOwnershipRule struct {
	capability                      string
	harnessForbiddenPackages        []string
	harnessForbiddenDeclarations    []string
	enterpriseForbiddenDeclarations []string
}

var capabilityOwnershipRules = []capabilityOwnershipRule{
	{
		capability: "Run/Step/Attempt/Effect",
		enterpriseForbiddenDeclarations: []string{
			"StateMachineKernel", "RunState", "StepState", "AttemptState", "EffectState", "RunJournal",
		},
	},
	{
		capability: "Scheduler",
		enterpriseForbiddenDeclarations: []string{
			"Scheduler", "ReadyQueue", "LeaseManager", "FenceManager", "AdmissionController",
		},
	},
	{
		capability: "Model",
		harnessForbiddenDeclarations: []string{
			"ModelSelector", "ModelConfiguration", "ModelRoutingPolicy", "ProviderRegistry",
		},
		enterpriseForbiddenDeclarations: []string{"ModelEffectStateMachine", "ModelAttemptState"},
	},
	{
		capability: "Tool",
		harnessForbiddenDeclarations: []string{
			"ToolCatalogManager", "ToolCatalogRegistry", "ToolCatalogCompiler", "ToolAuthorization", "ToolBusinessHandler", "ToolFactory",
		},
		enterpriseForbiddenDeclarations: []string{"EffectStateMachine", "EffectJournal", "EffectReceipt"},
	},
	{
		capability: "Interaction",
		harnessForbiddenDeclarations: []string{
			"InteractionQuestion", "ApprovalQuestion", "BusinessConfirmationPolicy",
		},
		enterpriseForbiddenDeclarations: []string{"InteractionStateMachine", "InteractionWaitState"},
	},
	{
		capability:                      "Terminal",
		harnessForbiddenDeclarations:    []string{"TerminalSelector", "DeliverySelector"},
		enterpriseForbiddenDeclarations: []string{"TerminalStateMachine"},
	},
	{
		capability: "Context",
		harnessForbiddenDeclarations: []string{
			"ConversationHistory", "AttachmentRepository", "ProductContextProvider",
		},
		enterpriseForbiddenDeclarations: []string{"ContextBudget", "ContextComposer", "AdmittedContextSnapshot"},
	},
	{
		capability: "Source Lineage",
		harnessForbiddenDeclarations: []string{
			"SourceOwner", "RevocationEvent", "AuthorizationEpochProvider",
		},
		enterpriseForbiddenDeclarations: []string{"LineageDAG", "RevocationBarrier", "ContextAdmission"},
	},
	{
		capability:                      "Trust/Injection",
		harnessForbiddenDeclarations:    []string{"DeploymentInstructionOwner", "BusinessSourceClassifier"},
		enterpriseForbiddenDeclarations: []string{"ContextTrust", "TrustTaxonomy"},
	},
	{
		capability: "Memory",
		harnessForbiddenDeclarations: []string{
			"MemoryRepository", "MemoryStore", "MemoryCRUD", "MemoryOwnerScope",
		},
		enterpriseForbiddenDeclarations: []string{"MemoryPipeline", "MemoryCandidateSelector"},
	},
	{
		capability:               "Agent/Skill",
		harnessForbiddenPackages: []string{"agent", "skill"},
		harnessForbiddenDeclarations: []string{
			"AgentDefinition", "AgentCompiler", "AgentPublisher", "AgentRepository",
			"SkillDefinition", "SkillCompiler", "SkillPublisher", "SkillRepository",
		},
	},
	{
		capability:                   "Conversation",
		harnessForbiddenPackages:     []string{"conversation"},
		harnessForbiddenDeclarations: []string{"Conversation"},
	},
	{
		capability:               "Task",
		harnessForbiddenPackages: []string{"task"},
		harnessForbiddenDeclarations: []string{
			"TaskDefinition", "TaskRequest", "TaskResult", "TaskProjection", "TaskRepository", "TaskService",
		},
	},
	{
		capability: "Delegation",
		harnessForbiddenDeclarations: []string{
			"DelegationAgreement", "DelegationParticipant", "DelegationSharing", "DelegationDelivery",
		},
		enterpriseForbiddenDeclarations: []string{"DelegationSupervisor", "ParentChildSupervisor"},
	},
	{
		capability:               "Artifact",
		harnessForbiddenPackages: []string{"artifact"},
		harnessForbiddenDeclarations: []string{
			"ArtifactEntity", "ArtifactVersion", "ArtifactSource", "ArtifactExporter", "ArtifactStore", "ArtifactRepository",
		},
	},
	{
		capability: "Authorization",
		harnessForbiddenDeclarations: []string{
			"BusinessAction", "Actor", "Tenant", "DataAuthorization",
		},
	},
	{
		capability: "Observability",
		harnessForbiddenDeclarations: []string{
			"EnterpriseEndpoint", "BusinessOperation", "SLOProjection",
		},
		enterpriseForbiddenDeclarations: []string{"RunMetrics", "StepMetrics", "AttemptMetrics", "EffectMetrics"},
	},
}

func walkArchitectureGoFiles(t *testing.T, root string, includeTests bool, visit func(string, *ast.File)) {
	t.Helper()
	if _, err := os.Stat(root); os.IsNotExist(err) {
		return
	} else if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	if err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		if !strings.HasSuffix(path, ".go") || !includeTests && strings.HasSuffix(path, "_test.go") {
			return nil
		}
		file, err := parser.ParseFile(fset, path, nil, parser.ParseComments)
		if err != nil {
			return err
		}
		visit(path, file)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestRunRuntimeUsesPrecompiledStoresWithoutCapabilityAssertions(t *testing.T) {
	content, err := os.ReadFile(filepath.Join("..", "execution", "run_runtime.go"))
	if err != nil {
		t.Fatal(err)
	}
	source := string(content)
	for _, forbidden := range []string{".(harnessports.CommitDecisionStore)", ".(harnessports.PreparedEffectStore)"} {
		if strings.Contains(source, forbidden) {
			t.Fatalf("Run Runtime discovers %s in the execution hot path", forbidden)
		}
	}
	if !strings.Contains(source, "stores harnessports.RunStores") {
		t.Fatal("Run Runtime does not require the startup-compiled RunStores object")
	}
}

func TestTaskAndInteractiveCannotBypassHarnessRuntime(t *testing.T) {
	paths := []string{
		filepath.Join("..", "application", "task_state_service.go"),
		filepath.Join("..", "application", "task_kernel_runtime.go"),
		filepath.Join("..", "application", "interactive_state_service.go"),
		filepath.Join("..", "application", "interactive_kernel_runtime.go"),
	}
	for _, path := range paths {
		content, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(content), "runRuntime != nil") {
			t.Fatalf("%s retains an optional Runtime compatibility branch", path)
		}
	}

	admissions := map[string][]string{
		filepath.Join("..", "infrastructure", "persistence", "database", "agent", "agent_task_run_store.go"): {
			"return s.create(ctx, run, nil)",
		},
		filepath.Join("..", "infrastructure", "persistence", "database", "agent", "agent_interactive_run_store.go"): {
			"return s.createInteractiveRun(ctx, run, nil)",
		},
	}
	for path, forbidden := range admissions {
		content, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, expression := range forbidden {
			if strings.Contains(string(content), expression) {
				t.Fatalf("%s retains legacy admission %q", path, expression)
			}
		}
	}

	legacyRemotePaths := []string{
		"/agent/v1/internal/execution-state/task-runs/create\"",
		"/agent/v1/internal/execution-state/interactive-runs/create\"",
		"/agent/v1/internal/execution-state/interactive-runs/handoff\"",
		"/agent/v1/internal/execution-state/interactive-runs/handoff-harness\"",
		"/agent/v1/internal/execution-state/interactive-runs/save\"",
	}
	for _, path := range []string{
		filepath.Join("..", "assembly", "saas", "repositories.go"),
		filepath.Join("..", "transport", "http", "saas", "authorization_actions.go"),
		filepath.Join("..", "transport", "http", "saas", "repositories.go"),
	} {
		content, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, endpoint := range legacyRemotePaths {
			if strings.Contains(string(content), endpoint) {
				t.Fatalf("%s exposes legacy execution endpoint %q", path, endpoint)
			}
		}
	}
}

func parsedImports(t *testing.T, path string, file *ast.File) []string {
	t.Helper()
	imports := make([]string, 0, len(file.Imports))
	for _, spec := range file.Imports {
		value, err := strconv.Unquote(spec.Path.Value)
		if err != nil {
			t.Fatalf("%s contains invalid import %s: %v", path, spec.Path.Value, err)
		}
		imports = append(imports, value)
	}
	return imports
}

func hasImportPrefix(value string, prefixes ...string) bool {
	for _, prefix := range prefixes {
		if value == prefix || strings.HasPrefix(value, prefix+"/") {
			return true
		}
	}
	return false
}

func harnessImportViolation(imported string) bool {
	if hasImportPrefix(imported, harnessForbiddenImports...) {
		return true
	}
	const domainryPrefix = "github.com/domainry/"
	if !strings.HasPrefix(imported, domainryPrefix) {
		return false
	}
	repository := strings.Split(strings.TrimPrefix(imported, domainryPrefix), "/")[0]
	switch repository {
	case "domainry-agent", "domainry-foundation", "domainry-tools-sdk":
		return false
	default:
		return true
	}
}

func enterpriseImportViolation(imported string) bool {
	return imported == "database/sql" || imported == "net/http" || hasImportPrefix(imported, enterpriseForbiddenImports...)
}

func harnessLayerImportAllowed(imported string, allowed []string) bool {
	const prefix = agentModulePath + "/"
	if !strings.HasPrefix(imported, prefix) {
		return true
	}
	local := strings.TrimPrefix(imported, prefix)
	for _, dependency := range allowed {
		if local == dependency || strings.HasPrefix(local, dependency+"/") {
			return true
		}
	}
	return false
}

func kernelLiteralViolation(literal string) bool {
	return kernelForbiddenLiterals[literal] || strings.HasPrefix(literal, "coding_")
}

func TestConversationBaseExecutionUsesRegisteredToolAdapters(t *testing.T) {
	path := filepath.Join("..", "application", "conversation_execution.go")
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	targets := map[string]bool{
		"executeConversationTools":          false,
		"executeConversationToolWithParent": false,
		"reauthorizeExecutionInputs":        false,
	}
	for _, declaration := range file.Decls {
		function, ok := declaration.(*ast.FuncDecl)
		if !ok || function.Recv == nil || function.Body == nil {
			continue
		}
		if _, targeted := targets[function.Name.Name]; !targeted {
			continue
		}
		targets[function.Name.Name] = true
		ast.Inspect(function.Body, func(node ast.Node) bool {
			switch value := node.(type) {
			case *ast.SelectorExpr:
				if value.Sel.Name == "ConversationCodeToolKey" || value.Sel.Name == "IsConversationCodingTool" {
					t.Errorf("%s contains concrete Code/Coding dispatch at %s", function.Name.Name, fset.Position(value.Pos()))
				}
			case *ast.ForStmt, *ast.RangeStmt:
				ast.Inspect(value, func(child ast.Node) bool {
					call, ok := child.(*ast.CallExpr)
					if !ok {
						return true
					}
					selector, ok := call.Fun.(*ast.SelectorExpr)
					if ok && selector.Sel.Name == "executeConversationTool" {
						t.Errorf("%s loops over the single Tool execution pipeline at %s", function.Name.Name, fset.Position(call.Pos()))
					}
					return true
				})
			}
			return true
		})
	}
	for name, found := range targets {
		if !found {
			t.Errorf("Conversation base execution function %s was not found", name)
		}
	}
}

func TestConversationCodeNestedToolsCannotBypassEffectJournal(t *testing.T) {
	codePath := filepath.Join("..", "application", "conversation_code.go")
	codeSource, err := os.ReadFile(codePath)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"executeConversationToolWithParent(", "BeginExecutionSubtool(", "FinishExecutionTool("} {
		if strings.Contains(string(codeSource), forbidden) {
			t.Fatalf("%s still dispatches nested Tools through legacy execution path %q", codePath, forbidden)
		}
	}
	effectPath := filepath.Join("..", "application", "conversation_code_tool_effect.go")
	effectSource, err := os.ReadFile(effectPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, required := range []string{"effectRuntime.RunBatch(", "conversationEffectProjectionCompiler", "parentCallID"} {
		if !strings.Contains(string(effectSource), required) {
			t.Fatalf("%s does not contain nested Effect evidence %q", effectPath, required)
		}
	}
}

func TestConversationOrdinaryToolsCannotBypassEffectJournal(t *testing.T) {
	effectPath := filepath.Join("..", "application", "conversation_tool_effect_execution.go")
	effectRaw, err := os.ReadFile(effectPath)
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, effectPath, effectRaw, 0)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, declaration := range file.Decls {
		function, ok := declaration.(*ast.FuncDecl)
		if !ok || function.Name.Name != "executeConversationToolEffectBatch" || function.Body == nil {
			continue
		}
		found = true
		start := fset.Position(function.Body.Pos()).Offset
		end := fset.Position(function.Body.End()).Offset
		body := string(effectRaw[start:end])
		for _, bypass := range []string{
			"len(s.lifecyclePolicies)",
			"len(s.lifecycleObservers)",
			"claim.Run.Plan != nil",
			"len(definition.ExecutionPlan)",
		} {
			if strings.Contains(body, bypass) {
				t.Errorf("ordinary Tool Effect path can bypass the Journal through %q", bypass)
			}
		}
		if !strings.Contains(body, `conversationFailure("unavailable", "tool_effect_unavailable")`) {
			t.Error("missing Effect runtime can fall through to the direct Tool Adapter")
		}
	}
	if !found {
		t.Fatal("executeConversationToolEffectBatch was not found")
	}

	adapterPath := filepath.Join("..", "application", "conversation_tool_execution_adapter.go")
	adapterRaw, err := os.ReadFile(adapterPath)
	if err != nil {
		t.Fatal(err)
	}
	adapterSource := string(adapterRaw)
	guard := strings.Index(adapterSource, `if input.parentID == ""`)
	invoke := strings.Index(adapterSource, "s.conversationOptions().ToolHost.InvokeConversationTool")
	if guard < 0 || invoke < 0 || guard > invoke || !strings.Contains(adapterSource[guard:invoke], `"tool_effect_required"`) {
		t.Fatal("conversationProductToolExecutionAdapter does not fail closed before a top-level host invocation")
	}
}

func TestExecutionCoreDoesNotBranchOnConcreteToolKeys(t *testing.T) {
	targets := []string{filepath.Join("..", "application", "conversation_execution.go")}
	executionRoot := filepath.Join("..", "execution")
	err := filepath.WalkDir(executionRoot, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if !entry.IsDir() && strings.HasSuffix(path, ".go") && !strings.HasSuffix(path, "_test.go") {
			targets = append(targets, path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range targets {
		fileSet := token.NewFileSet()
		file, parseErr := parser.ParseFile(fileSet, path, nil, 0)
		if parseErr != nil {
			t.Fatal(parseErr)
		}
		ast.Inspect(file, func(node ast.Node) bool {
			switch value := node.(type) {
			case *ast.SelectorExpr:
				if strings.HasPrefix(value.Sel.Name, "AgentTool") || value.Sel.Name == "ConversationCodeToolKey" || value.Sel.Name == "IsConversationCodingTool" {
					t.Errorf("%s branches on concrete Tool symbol %s at %s", path, value.Sel.Name, fileSet.Position(value.Pos()))
				}
			case *ast.BasicLit:
				if value.Kind != token.STRING {
					return true
				}
				literal, unquoteErr := strconv.Unquote(value.Value)
				if unquoteErr != nil {
					return true
				}
				if literal == "execution_read" || literal == "tool_result_read" || literal == "run_code" || literal == "skill_load" || literal == "completion_submit" || literal == "plan_update" {
					t.Errorf("%s branches on concrete Tool key %q at %s", path, literal, fileSet.Position(value.Pos()))
				}
			}
			return true
		})
	}
}

func TestRunSourceValidationUsesCompiledRepositoryPorts(t *testing.T) {
	for _, path := range []string{
		filepath.Join("..", "application", "run_execution_sources.go"),
		filepath.Join("..", "application", "interactive_run_execution_source.go"),
	} {
		fileSet := token.NewFileSet()
		file, err := parser.ParseFile(fileSet, path, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		found := 0
		for _, declaration := range file.Decls {
			function, ok := declaration.(*ast.FuncDecl)
			if !ok || function.Name.Name != "ValidateActiveRuns" || function.Body == nil {
				continue
			}
			found++
			ast.Inspect(function.Body, func(node ast.Node) bool {
				if assertion, ok := node.(*ast.TypeAssertExpr); ok {
					t.Errorf("%s discovers a Repository capability in ValidateActiveRuns at %s", path, fileSet.Position(assertion.Pos()))
				}
				return true
			})
		}
		if found == 0 {
			t.Errorf("%s has no Run source startup validator", path)
		}
	}
}

func TestPersistencePredicatesDoNotUseJSONSnapshots(t *testing.T) {
	predicateBuilders := map[string]bool{
		"Equal": true, "NotEqual": true, "In": true, "NotIn": true,
		"LessThan": true, "LessThanOrEqual": true, "GreaterThan": true, "GreaterThanOrEqual": true,
		"Like": true, "IsNull": true, "IsNotNull": true,
	}
	root := filepath.Join("..", "infrastructure", "persistence", "database", "agent")
	walkArchitectureGoFiles(t, root, false, func(path string, file *ast.File) {
		ast.Inspect(file, func(node ast.Node) bool {
			switch value := node.(type) {
			case *ast.CallExpr:
				selector, ok := value.Fun.(*ast.SelectorExpr)
				if !ok || !predicateBuilders[selector.Sel.Name] || len(value.Args) == 0 {
					return true
				}
				column, ok := value.Args[0].(*ast.BasicLit)
				if !ok || column.Kind != token.STRING {
					return true
				}
				name, err := strconv.Unquote(column.Value)
				if err != nil {
					t.Errorf("%s has invalid predicate column %s: %v", path, column.Value, err)
					return true
				}
				if strings.HasSuffix(strings.ToLower(strings.TrimSpace(name)), "_json") {
					t.Errorf("%s uses JSON snapshot %q in %s predicate; promote the field to a physical column", path, name, selector.Sel.Name)
				}
			case *ast.BasicLit:
				if value.Kind != token.STRING {
					return true
				}
				literal, err := strconv.Unquote(value.Value)
				if err != nil {
					return true
				}
				normalized := strings.ToLower(strings.Join(strings.Fields(literal), " "))
				for _, function := range []string{"json_extract(", "json_each(", "json_value(", "json_query("} {
					if strings.Contains(normalized, function) {
						t.Errorf("%s uses %s against a JSON snapshot; promote queried state to a physical column", path, function)
					}
				}
				predicate := normalized
				if where := strings.LastIndex(predicate, "where "); where >= 0 {
					predicate = predicate[where:]
					for _, boundary := range []string{" returning ", " group by ", " order by ", " limit ", " having ", " union "} {
						if index := strings.Index(predicate, boundary); index >= 0 {
							predicate = predicate[:index]
						}
					}
				}
				if strings.HasPrefix(predicate, "where ") && strings.Contains(predicate, "_json") {
					t.Errorf("%s contains raw SQL with a JSON snapshot in its WHERE clause", path)
				}
			}
			return true
		})
	})
}

func identifierContainsWords(identifier, forbidden string) bool {
	words := identifierWords(identifier)
	needle := identifierWords(forbidden)
	if len(needle) == 0 || len(needle) > len(words) {
		return false
	}
	for start := 0; start+len(needle) <= len(words); start++ {
		matched := true
		for offset := range needle {
			if !strings.EqualFold(words[start+offset], needle[offset]) {
				matched = false
				break
			}
		}
		if matched {
			return true
		}
	}
	return false
}

func identifierWords(identifier string) []string {
	runes := []rune(identifier)
	if len(runes) == 0 {
		return nil
	}
	words := []string{}
	start := 0
	for index := 1; index < len(runes); index++ {
		previous, current := runes[index-1], runes[index]
		nextLower := index+1 < len(runes) && unicode.IsLower(runes[index+1])
		boundary := unicode.IsUpper(current) && (unicode.IsLower(previous) || unicode.IsDigit(previous) || unicode.IsUpper(previous) && nextLower) || unicode.IsDigit(current) != unicode.IsDigit(previous) && (unicode.IsDigit(current) || unicode.IsDigit(previous))
		if boundary {
			words = append(words, string(runes[start:index]))
			start = index
		}
	}
	return append(words, string(runes[start:]))
}

func ownershipDeclarationViolation(layer ownershipLayer, identifier string) (string, string, bool) {
	for _, rule := range capabilityOwnershipRules {
		patterns := rule.harnessForbiddenDeclarations
		if layer == ownershipEnterprise {
			patterns = rule.enterpriseForbiddenDeclarations
		}
		for _, pattern := range patterns {
			if identifierContainsWords(identifier, pattern) {
				return rule.capability, pattern, true
			}
		}
	}
	return "", "", false
}

func ownershipPackageViolation(layer ownershipLayer, root, path string) (string, string, bool) {
	if layer != ownershipHarness {
		return "", "", false
	}
	relative, err := filepath.Rel(filepath.Clean(root), filepath.Clean(filepath.Dir(path)))
	if err != nil || relative == "." || relative == "" || strings.HasPrefix(relative, "..") {
		return "", "", false
	}
	segments := strings.Split(filepath.ToSlash(relative), "/")
	for _, rule := range capabilityOwnershipRules {
		for _, forbidden := range rule.harnessForbiddenPackages {
			for _, segment := range segments {
				if strings.EqualFold(segment, forbidden) {
					return rule.capability, forbidden, true
				}
			}
		}
	}
	return "", "", false
}

func declaredOwnershipNames(file *ast.File) []string {
	names := make([]string, 0, len(file.Decls))
	for _, declaration := range file.Decls {
		switch value := declaration.(type) {
		case *ast.FuncDecl:
			names = append(names, value.Name.Name)
		case *ast.GenDecl:
			for _, specification := range value.Specs {
				switch typed := specification.(type) {
				case *ast.TypeSpec:
					names = append(names, typed.Name.Name)
				case *ast.ValueSpec:
					for _, name := range typed.Names {
						names = append(names, name.Name)
					}
				}
			}
		}
	}
	return names
}

func checkCapabilityOwnership(t *testing.T, layer ownershipLayer, root string) {
	t.Helper()
	walkArchitectureGoFiles(t, root, false, func(path string, file *ast.File) {
		if capability, forbidden, violation := ownershipPackageViolation(layer, root, path); violation {
			t.Errorf("%s package %s claims Enterprise-owned %s capability via package segment %q", layer, filepath.Dir(path), capability, forbidden)
		}
		for _, name := range declaredOwnershipNames(file) {
			if capability, forbidden, violation := ownershipDeclarationViolation(layer, name); violation {
				t.Errorf("%s declaration %s in %s claims %s responsibility reserved by the other layer (matched %q)", layer, name, path, capability, forbidden)
			}
		}
	})
}

func TestHarnessDoesNotDependOnEnterpriseOrConcreteAdapters(t *testing.T) {
	walkArchitectureGoFiles(t, "../harness", true, func(path string, file *ast.File) {
		for _, imported := range parsedImports(t, path, file) {
			if harnessImportViolation(imported) {
				t.Errorf("%s imports Enterprise, a concrete adapter, or a Domainry product contract/implementation: %s", path, imported)
			}
		}
	})
}

func TestHarnessLayerDependencyMatrix(t *testing.T) {
	type rule struct {
		root    string
		allowed []string
	}
	rules := []rule{
		{root: "../harness/model"},
		{root: "../harness/kernel", allowed: []string{"internal/harness/model", "internal/harness/policy"}},
		{root: "../harness/policy", allowed: []string{"internal/harness/model"}},
		{root: "../harness/runtime", allowed: []string{"internal/harness/kernel", "internal/harness/model", "internal/harness/policy", "internal/harness/ports"}},
		{root: "../harness/context", allowed: []string{"internal/harness/model", "internal/harness/ports", "internal/harness/policy"}},
		{root: "../harness/memory", allowed: []string{"internal/harness/model", "internal/harness/ports", "internal/harness/policy"}},
	}
	for _, current := range rules {
		current := current
		t.Run(strings.TrimPrefix(current.root, "../harness/"), func(t *testing.T) {
			walkArchitectureGoFiles(t, current.root, true, func(path string, file *ast.File) {
				for _, imported := range parsedImports(t, path, file) {
					if !harnessLayerImportAllowed(imported, current.allowed) {
						t.Errorf("%s imports %s outside its allowed Harness layer dependencies %v", path, imported, current.allowed)
					}
				}
			})
		})
	}
}

func TestEnterpriseDoesNotDependOnConcreteAdaptersOrHarnessRuntime(t *testing.T) {
	walkArchitectureGoFiles(t, "../enterprise", true, func(path string, file *ast.File) {
		for _, imported := range parsedImports(t, path, file) {
			if enterpriseImportViolation(imported) {
				t.Errorf("%s imports a concrete adapter or Harness runtime implementation: %s", path, imported)
			}
		}
	})
}

func TestCapabilityOwnershipTableBoundaries(t *testing.T) {
	checkCapabilityOwnership(t, ownershipHarness, "../harness")
	checkCapabilityOwnership(t, ownershipEnterprise, "../enterprise")
}

func TestHarnessKernelUsesOnlyDeterministicInputs(t *testing.T) {
	forbiddenTimeCalls := map[string]bool{
		"After": true, "AfterFunc": true, "NewTicker": true, "NewTimer": true,
		"Now": true, "Since": true, "Sleep": true, "Tick": true,
	}
	forbiddenIdentifierParts := []string{
		"ActionKey", "AgentTask", "Artifact", "Conversation", "Feedback",
		"Project", "RecordID", "TaskDefinition", "TaskRequest", "Tenant",
	}

	walkArchitectureGoFiles(t, "../harness", false, func(path string, file *ast.File) {
		directory := filepath.Clean(filepath.Dir(path))
		kernelRoot := filepath.Clean("../harness/kernel")
		if directory != filepath.Clean("../harness") && directory != kernelRoot && !strings.HasPrefix(directory, kernelRoot+string(filepath.Separator)) {
			return
		}
		aliases := map[string]string{}
		for _, spec := range file.Imports {
			imported, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				t.Fatalf("%s contains invalid import: %v", path, err)
			}
			if kernelForbiddenImports[imported] {
				t.Errorf("%s imports nondeterministic or concrete dependency %s", path, imported)
			}
			name := filepath.Base(imported)
			if spec.Name != nil {
				name = spec.Name.Name
			}
			aliases[name] = imported
		}
		ast.Inspect(file, func(node ast.Node) bool {
			switch value := node.(type) {
			case *ast.GoStmt:
				t.Errorf("%s starts a goroutine inside the pure Kernel", path)
			case *ast.ChanType:
				t.Errorf("%s declares a channel inside the pure Kernel", path)
			case *ast.CallExpr:
				selector, ok := value.Fun.(*ast.SelectorExpr)
				if !ok {
					break
				}
				owner, ok := selector.X.(*ast.Ident)
				if ok && aliases[owner.Name] == "time" && forbiddenTimeCalls[selector.Sel.Name] {
					t.Errorf("%s calls time.%s; time must enter the Kernel as a Signal", path, selector.Sel.Name)
				}
			case *ast.BasicLit:
				if value.Kind != token.STRING {
					break
				}
				literal, err := strconv.Unquote(value.Value)
				if err == nil && kernelLiteralViolation(literal) {
					t.Errorf("%s contains concrete product Tool/Action key %q", path, literal)
				}
			case *ast.Ident:
				for _, part := range forbiddenIdentifierParts {
					if identifierContainsWords(value.Name, part) {
						t.Errorf("%s contains Enterprise DTO identifier %q", path, value.Name)
						break
					}
				}
			}
			return true
		})
	})
}

func TestHarnessGuardPredicatesRejectKnownArchitectureViolations(t *testing.T) {
	tests := []struct {
		name      string
		violation bool
	}{
		{name: "Harness to Enterprise", violation: harnessImportViolation(agentModulePath + "/internal/enterprise/task")},
		{name: "Harness to legacy application", violation: harnessImportViolation(agentModulePath + "/internal/application")},
		{name: "Harness to agent SDK", violation: harnessImportViolation("github.com/domainry/domainry-agent-sdk")},
		{name: "Enterprise to SQL adapter", violation: enterpriseImportViolation("database/sql")},
		{name: "Enterprise to Harness runtime", violation: enterpriseImportViolation(agentModulePath + "/internal/harness/runtime")},
		{name: "Kernel to ports", violation: !harnessLayerImportAllowed(agentModulePath+"/internal/harness/ports", []string{"internal/harness/model", "internal/harness/policy"})},
		{name: "Kernel to SQL", violation: kernelForbiddenImports["database/sql"]},
		{name: "Kernel concrete tool key", violation: kernelLiteralViolation("ask_user")},
		{name: "Kernel concrete coding prefix", violation: kernelLiteralViolation("coding_read")},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if !test.violation {
				t.Fatal("known architecture violation was accepted")
			}
		})
	}
	for _, allowed := range []string{
		"errors",
		"github.com/domainry/domainry-foundation/worker",
		"github.com/domainry/domainry-tools-sdk",
		agentModulePath + "/internal/harness/model",
	} {
		if harnessImportViolation(allowed) {
			t.Errorf("allowed Harness dependency was rejected: %s", allowed)
		}
	}
	if identifierContainsWords("ProjectionMutation", "Project") {
		t.Error("Projection was mistaken for the Enterprise Project DTO")
	}
	if !identifierContainsWords("ConversationProjection", "Conversation") || !identifierContainsWords("AgentTaskRun", "AgentTask") {
		t.Error("Enterprise DTO word boundary detection missed a known identifier")
	}
	seenCapabilities := map[string]bool{}
	for _, rule := range capabilityOwnershipRules {
		if strings.TrimSpace(rule.capability) == "" || seenCapabilities[rule.capability] {
			t.Errorf("capability ownership rule has an empty or duplicate name %q", rule.capability)
		}
		seenCapabilities[rule.capability] = true
		if len(rule.harnessForbiddenPackages)+len(rule.harnessForbiddenDeclarations)+len(rule.enterpriseForbiddenDeclarations) == 0 {
			t.Errorf("capability ownership rule %s has no executable boundary", rule.capability)
		}
		for _, name := range rule.harnessForbiddenDeclarations {
			if _, _, violation := ownershipDeclarationViolation(ownershipHarness, "Fixture"+name); !violation {
				t.Errorf("Harness counterexample %s for %s was accepted", name, rule.capability)
			}
		}
		for _, name := range rule.enterpriseForbiddenDeclarations {
			if _, _, violation := ownershipDeclarationViolation(ownershipEnterprise, "Fixture"+name); !violation {
				t.Errorf("Enterprise counterexample %s for %s was accepted", name, rule.capability)
			}
		}
	}
	if len(seenCapabilities) != 17 {
		t.Errorf("ownership manifest covers %d capabilities, want 17 rows from the design table", len(seenCapabilities))
	}
	for _, fixture := range []struct {
		layer ownershipLayer
		name  string
	}{
		{layer: ownershipHarness, name: "RunEnvelope"},
		{layer: ownershipHarness, name: "RunModeTask"},
		{layer: ownershipHarness, name: "EffectKindTool"},
		{layer: ownershipHarness, name: "ArtifactReference"},
		{layer: ownershipEnterprise, name: "ConversationProjection"},
		{layer: ownershipEnterprise, name: "TaskDefinition"},
		{layer: ownershipEnterprise, name: "MemoryRepository"},
	} {
		if capability, pattern, violation := ownershipDeclarationViolation(fixture.layer, fixture.name); violation {
			t.Errorf("allowed %s declaration %s was rejected as %s/%s", fixture.layer, fixture.name, capability, pattern)
		}
	}
	if _, _, violation := ownershipPackageViolation(ownershipHarness, "../harness", "../harness/conversation/service.go"); !violation {
		t.Error("Harness conversation package counterexample was accepted")
	}
	file, err := parser.ParseFile(token.NewFileSet(), "forwarder.go", `package fixture
func Forward(value int) int { return Other(value) }
func Own(value int) int { value++; return value }
`, 0)
	if err != nil {
		t.Fatal(err)
	}
	functions := map[string]*ast.FuncDecl{}
	for _, declaration := range file.Decls {
		if function, ok := declaration.(*ast.FuncDecl); ok {
			functions[function.Name.Name] = function
		}
	}
	if !pureForwardingFunction(functions["Forward"]) {
		t.Error("pure forwarding function was not detected")
	}
	if pureForwardingFunction(functions["Own"]) {
		t.Error("owned behavior was mistaken for a forwarding function")
	}
}

func TestModuleUsesOnlyReleasedPackageDependencies(t *testing.T) {
	root := filepath.Clean("../..")
	for _, forbidden := range []string{"go.work", "go.work.sum", "vendor"} {
		path := filepath.Join(root, forbidden)
		if _, err := os.Stat(path); err == nil {
			t.Errorf("repository contains forbidden local dependency source %s", path)
		} else if !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}
	path := filepath.Join(root, "go.mod")
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := modfile.Parse(path, content, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(parsed.Replace) != 0 {
		for _, replacement := range parsed.Replace {
			t.Errorf("go.mod contains forbidden replace %s => %s", replacement.Old.Path, replacement.New.Path)
		}
	}
	for _, requirement := range parsed.Require {
		if requirement.Mod.Version == "" || requirement.Mod.Version == "v0.0.0-00010101000000-000000000000" {
			t.Errorf("go.mod dependency %s does not use a released version", requirement.Mod.Path)
		}
	}
}

func TestTargetArchitecturePackagesOwnCodeAndHaveConsumers(t *testing.T) {
	targetRoots := []string{"../harness", "../enterprise", "../adapters"}
	type packageEvidence struct {
		files         []string
		owned         bool
		onlyAliases   bool
		consumerPaths map[string]bool
	}
	packages := map[string]*packageEvidence{}
	for _, root := range targetRoots {
		walkArchitectureGoFiles(t, root, false, func(path string, file *ast.File) {
			directory, err := filepath.Abs(filepath.Dir(path))
			if err != nil {
				t.Fatal(err)
			}
			evidence := packages[directory]
			if evidence == nil {
				evidence = &packageEvidence{onlyAliases: true, consumerPaths: map[string]bool{}}
				packages[directory] = evidence
			}
			evidence.files = append(evidence.files, path)
			for _, declaration := range file.Decls {
				switch value := declaration.(type) {
				case *ast.FuncDecl:
					if !pureForwardingFunction(value) {
						evidence.owned = true
						evidence.onlyAliases = false
					}
				case *ast.GenDecl:
					for _, spec := range value.Specs {
						switch typed := spec.(type) {
						case *ast.TypeSpec:
							if !typed.Assign.IsValid() {
								evidence.owned = true
								evidence.onlyAliases = false
							}
						case *ast.ValueSpec:
							if valueSpecOwnsDefinition(typed) {
								evidence.owned = true
								evidence.onlyAliases = false
							}
						}
					}
				}
			}
		})
	}
	if len(packages) == 0 {
		return
	}

	moduleRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	walkArchitectureGoFiles(t, moduleRoot, false, func(path string, file *ast.File) {
		if strings.Contains(path, string(filepath.Separator)+"docs"+string(filepath.Separator)+"evidence"+string(filepath.Separator)) {
			return
		}
		for _, imported := range parsedImports(t, path, file) {
			const prefix = agentModulePath + "/"
			if !strings.HasPrefix(imported, prefix) {
				continue
			}
			directory := filepath.Clean(filepath.Join(moduleRoot, strings.TrimPrefix(imported, agentModulePath+"/")))
			consumerDirectory, err := filepath.Abs(filepath.Dir(path))
			if err != nil {
				t.Fatal(err)
			}
			if evidence := packages[directory]; evidence != nil && consumerDirectory != directory {
				evidence.consumerPaths[path] = true
			}
		}
	})

	directories := make([]string, 0, len(packages))
	for directory := range packages {
		directories = append(directories, directory)
	}
	sort.Strings(directories)
	for _, directory := range directories {
		evidence := packages[directory]
		if !evidence.owned || evidence.onlyAliases {
			t.Errorf("target package %s is empty or only forwards type aliases", directory)
		}
		if len(evidence.consumerPaths) == 0 {
			t.Errorf("target package %s has no production consumer; do not create speculative packages", directory)
		}
	}
}

func TestEachAssemblyStartsExactlyOneRunExecutionRuntime(t *testing.T) {
	assemblies := map[string][]string{
		"module": {
			filepath.Join("..", "assembly", "module", "factory.go"),
			filepath.Join("..", "assembly", "module", "conversation_assembly.go"),
		},
		"saas": {filepath.Join("..", "assembly", "saas", "factory.go")},
	}
	for name, paths := range assemblies {
		t.Run(name, func(t *testing.T) {
			combined := ""
			for _, path := range paths {
				raw, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				combined += string(raw)
			}
			if count := strings.Count(combined, "NewRunExecutionRuntime("); count != 1 {
				t.Fatalf("%s Assembly RunExecutionRuntime constructors=%d want=1", name, count)
			}
			for _, forbidden := range []string{"StartWorker(", "StartOwnedRunExecutionRuntime("} {
				if strings.Contains(combined, forbidden) {
					t.Fatalf("%s Assembly starts a second execution supervisor through %s", name, forbidden)
				}
			}
		})
	}
}

func TestApplicationObjectsDoNotCreateDetachedBackgroundContexts(t *testing.T) {
	root, err := filepath.Abs("../application")
	if err != nil {
		t.Fatal(err)
	}
	walkArchitectureGoFiles(t, root, false, func(path string, file *ast.File) {
		if strings.HasSuffix(path, "_test.go") {
			return
		}
		contextAliases := map[string]bool{}
		for _, declaration := range file.Imports {
			importPath, unquoteErr := strconv.Unquote(declaration.Path.Value)
			if unquoteErr != nil || importPath != "context" {
				continue
			}
			name := "context"
			if declaration.Name != nil {
				name = declaration.Name.Name
			}
			if name != "_" && name != "." {
				contextAliases[name] = true
			}
		}
		ast.Inspect(file, func(node ast.Node) bool {
			call, ok := node.(*ast.CallExpr)
			if !ok {
				return true
			}
			selector, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || selector.Sel.Name != "Background" {
				return true
			}
			qualifier, ok := selector.X.(*ast.Ident)
			if ok && contextAliases[qualifier.Name] {
				t.Errorf("%s creates context.Background inside Application; receive the lifetime from composition", path)
			}
			return true
		})
	})
}

func TestConversationFacadeDoesNotOwnExecutionSupervisor(t *testing.T) {
	path := filepath.Join("..", "application", "conversation_service.go")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	content := string(raw)
	for _, forbidden := range []string{"NewRunExecutionRuntime(", "NewRunLeaseGuard(", ".Heartbeat(", "StartWakeableAdaptiveLoop(", "StartNamedLoop("} {
		if strings.Contains(content, forbidden) {
			t.Errorf("ConversationService still owns execution supervisor primitive %s", forbidden)
		}
	}
}

func TestInteractiveExecutionDoesNotCreateConversationBridge(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	forbidden := []string{"ConversationInteractiveRunner", "NewConversationInteractiveRunner"}
	walkArchitectureGoFiles(t, filepath.Join(root, "internal"), false, func(path string, file *ast.File) {
		if strings.HasSuffix(path, "_test.go") {
			return
		}
		ast.Inspect(file, func(node ast.Node) bool {
			identifier, ok := node.(*ast.Ident)
			if !ok {
				return true
			}
			for _, name := range forbidden {
				if identifier.Name == name {
					t.Errorf("Interactive execution must not create a hidden Conversation: %s contains %s", path, name)
				}
			}
			return true
		})
	})
}

func TestTaskIngressDoesNotOwnRunExecutionMethods(t *testing.T) {
	path := filepath.Join("..", "application", "task_execution_service.go")
	fileSet := token.NewFileSet()
	file, err := parser.ParseFile(fileSet, path, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	forbiddenMethods := map[string]bool{
		"executeClaim": true, "runProvider": true, "reconcileProvider": true,
		"awaitProvider": true, "materializeTaskAttachments": true,
		"failClaim": true, "cancelClaim": true, "notifyWorkflow": true,
		"resolveTaskMemoryContext": true, "submitTaskMemoryCandidates": true,
	}
	for _, declaration := range file.Decls {
		method, ok := declaration.(*ast.FuncDecl)
		if !ok || method.Recv == nil || len(method.Recv.List) != 1 || !forbiddenMethods[method.Name.Name] {
			continue
		}
		pointer, ok := method.Recv.List[0].Type.(*ast.StarExpr)
		if !ok {
			continue
		}
		owner, ok := pointer.X.(*ast.Ident)
		if ok && owner.Name == "TaskExecutionService" {
			t.Errorf("Task ingress must not own execution method %s", method.Name.Name)
		}
	}
}

func TestTaskRunSourceDoesNotRegainExtractedCapabilityState(t *testing.T) {
	forbiddenMethods := map[string]bool{
		"executeProviderEffect": true, "executeProviderCancelEffect": true, "notifyWorkflow": true,
		"materializeTaskAttachments": true, "reloadClaimedTask": true, "failClaim": true, "projectTaskCompletion": true,
	}
	for _, name := range []string{"task_execution_service.go", "run_execution_sources.go"} {
		path := filepath.Join("..", "application", name)
		fileSet := token.NewFileSet()
		file, err := parser.ParseFile(fileSet, path, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, declaration := range file.Decls {
			method, methodOK := declaration.(*ast.FuncDecl)
			if methodOK && method.Recv != nil && len(method.Recv.List) == 1 {
				pointer, pointerOK := method.Recv.List[0].Type.(*ast.StarExpr)
				if pointerOK {
					owner, ownerOK := pointer.X.(*ast.Ident)
					if ownerOK && owner.Name == "taskRunExecutionSourceAdapter" && forbiddenMethods[method.Name.Name] {
						t.Errorf("Task Run source regained extracted capability method %s at %s", method.Name.Name, fileSet.Position(method.Pos()))
					}
				}
			}
			generic, ok := declaration.(*ast.GenDecl)
			if !ok || generic.Tok != token.TYPE {
				continue
			}
			for _, specification := range generic.Specs {
				typeSpec, ok := specification.(*ast.TypeSpec)
				if !ok {
					continue
				}
				if typeSpec.Name.Name == "TaskRunExecutor" {
					t.Errorf("legacy TaskRunExecutor returned at %s", fileSet.Position(typeSpec.Pos()))
					continue
				}
				if typeSpec.Name.Name != "taskRunExecutionSourceAdapter" && typeSpec.Name.Name != "TaskExecutionService" {
					continue
				}
				structure, ok := typeSpec.Type.(*ast.StructType)
				if !ok {
					t.Fatalf("%s is not a struct", typeSpec.Name.Name)
				}
				for _, field := range structure.Fields.List {
					for _, fieldName := range field.Names {
						switch fieldName.Name {
						case "memoryProviders", "memoryRanker", "memoryRuntimeID", "providerEffects", "attachmentStorage", "runtimeID", "workflow":
							t.Errorf("%s regained extracted capability field %s at %s", typeSpec.Name.Name, fieldName.Name, fileSet.Position(field.Pos()))
						}
					}
				}
			}
		}
	}
}

func TestTaskAttachmentBatchDoesNotLoopOverSingularStorage(t *testing.T) {
	path := filepath.Join("..", "application", "task_execution_service.go")
	fileSet := token.NewFileSet()
	file, err := parser.ParseFile(fileSet, path, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, declaration := range file.Decls {
		function, ok := declaration.(*ast.FuncDecl)
		if !ok || function.Body == nil {
			continue
		}
		ast.Inspect(function.Body, func(node ast.Node) bool {
			loop, ok := node.(*ast.ForStmt)
			if !ok {
				if rangeLoop, rangeOK := node.(*ast.RangeStmt); rangeOK {
					loopBody := rangeLoop.Body
					ast.Inspect(loopBody, rejectSingularTaskAttachmentCall(t, fileSet))
				}
				return true
			}
			ast.Inspect(loop.Body, rejectSingularTaskAttachmentCall(t, fileSet))
			return true
		})
	}
}

func rejectSingularTaskAttachmentCall(t *testing.T, fileSet *token.FileSet) func(ast.Node) bool {
	return func(node ast.Node) bool {
		call, ok := node.(*ast.CallExpr)
		if !ok {
			return true
		}
		selector, ok := call.Fun.(*ast.SelectorExpr)
		if ok && (selector.Sel.Name == "PutAttachmentContent" || selector.Sel.Name == "ReadAttachmentContent") {
			t.Errorf("Task attachment collection loops over singular storage method %s at %s", selector.Sel.Name, fileSet.Position(call.Pos()))
		}
		return true
	}
}

func TestTaskApplicationCannotCallProviderDirectly(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", "application"))
	if err != nil {
		t.Fatal(err)
	}
	legacyMethods := map[string]bool{
		"runProvider": true, "reconcileProvider": true, "awaitProvider": true, "providerResultUncertain": true,
	}
	walkArchitectureGoFiles(t, root, false, func(path string, file *ast.File) {
		if strings.HasSuffix(path, "_test.go") {
			return
		}
		for _, declaration := range file.Decls {
			method, ok := declaration.(*ast.FuncDecl)
			if ok && legacyMethods[method.Name.Name] {
				t.Errorf("Task provider execution must use Enterprise Effect Handler: %s declares %s", path, method.Name.Name)
			}
		}
		ast.Inspect(file, func(node ast.Node) bool {
			call, ok := node.(*ast.CallExpr)
			if !ok {
				return true
			}
			method, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || method.Sel.Name != "Start" && method.Sel.Name != "Poll" && method.Sel.Name != "Cancel" {
				return true
			}
			field, ok := method.X.(*ast.SelectorExpr)
			if ok && field.Sel.Name == "provider" {
				t.Errorf("Task application must not call provider.%s directly: %s", method.Sel.Name, path)
			}
			return true
		})
	})
}

func TestApprovalExpiryDoesNotFallBackToSingleItemPersistence(t *testing.T) {
	path := filepath.Join("..", "application", "task_state_service.go")
	fileSet := token.NewFileSet()
	file, err := parser.ParseFile(fileSet, path, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, declaration := range file.Decls {
		function, ok := declaration.(*ast.FuncDecl)
		if !ok || function.Name.Name != "ExpireApprovals" || function.Body == nil {
			continue
		}
		found = true
		ast.Inspect(function.Body, func(node ast.Node) bool {
			call, ok := node.(*ast.CallExpr)
			if !ok {
				return true
			}
			selector, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			switch selector.Sel.Name {
			case "List", "ResolveApproval", "CommitDecision":
				t.Errorf("ExpireApprovals falls back to single-item method %s at %s", selector.Sel.Name, fileSet.Position(call.Pos()))
			}
			return true
		})
	}
	if !found {
		t.Fatal("TaskStateService.ExpireApprovals was not found")
	}
}

func TestRunStateServicesOnlyDiscoverRepositoryCapabilitiesAtConstruction(t *testing.T) {
	targets := map[string]string{
		filepath.Join("..", "application", "task_state_service.go"):        "compileTaskStatePorts",
		filepath.Join("..", "application", "interactive_state_service.go"): "compileInteractiveStatePorts",
	}
	for path, compiler := range targets {
		fileSet := token.NewFileSet()
		file, err := parser.ParseFile(fileSet, path, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		foundCompiler := false
		for _, declaration := range file.Decls {
			function, ok := declaration.(*ast.FuncDecl)
			if !ok || function.Body == nil {
				continue
			}
			if function.Name.Name == compiler {
				foundCompiler = true
				continue
			}
			ast.Inspect(function.Body, func(node ast.Node) bool {
				if _, ok := node.(*ast.TypeAssertExpr); ok {
					t.Errorf("%s dynamically discovers a repository capability outside %s at %s", function.Name.Name, compiler, fileSet.Position(node.Pos()))
				}
				return true
			})
		}
		if !foundCompiler {
			t.Errorf("%s is missing capability compiler %s", path, compiler)
		}
	}
}

func TestConversationRepositoryCapabilitiesAreOnlyDiscoveredByCompiler(t *testing.T) {
	root := filepath.Join("..", "application")
	walkArchitectureGoFiles(t, root, false, func(path string, file *ast.File) {
		if !strings.HasPrefix(filepath.Base(path), "conversation_") {
			return
		}
		fileSet := token.NewFileSet()
		parsed, err := parser.ParseFile(fileSet, path, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, declaration := range parsed.Decls {
			function, ok := declaration.(*ast.FuncDecl)
			if !ok || function.Body == nil || function.Name.Name == "conversationRepositoryPort" {
				continue
			}
			ast.Inspect(function.Body, func(node ast.Node) bool {
				assertion, ok := node.(*ast.TypeAssertExpr)
				if !ok {
					return true
				}
				switch source := assertion.X.(type) {
				case *ast.SelectorExpr:
					if source.Sel.Name == "repo" {
						t.Errorf("%s dynamically discovers a Conversation repository capability in %s at %s", path, function.Name.Name, fileSet.Position(assertion.Pos()))
					}
				case *ast.Ident:
					if source.Name == "repo" {
						t.Errorf("%s dynamically discovers a Conversation repository capability in %s at %s", path, function.Name.Name, fileSet.Position(assertion.Pos()))
					}
				}
				return true
			})
		}
	})
}

func TestExecutionServicesOnlyUseStartupCompiledCapabilities(t *testing.T) {
	forbidden := map[string]bool{
		"activeHarnessRuntimeValidator":      true,
		"AgentTaskMemoryStateService":        true,
		"ModelSnapshotProvider":              true,
		"taskProviderEffectSessionState":     true,
		"taskCurrentEffectSessionState":      true,
		"TaskAttachmentBatchStorage":         true,
		"interactiveRunExecutionState":       true,
		"interactiveModelEffectSessionState": true,
		"interactiveFailureState":            true,
	}
	targets := []string{
		filepath.Join("..", "application", "task_execution_service.go"),
		filepath.Join("..", "application", "task_memory.go"),
		filepath.Join("..", "application", "task_claim_outcome.go"),
		filepath.Join("..", "application", "interactive_execution_service.go"),
	}
	for _, path := range targets {
		fileSet := token.NewFileSet()
		file, err := parser.ParseFile(fileSet, path, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(file, func(node ast.Node) bool {
			assertion, ok := node.(*ast.TypeAssertExpr)
			if !ok || assertion.Type == nil {
				return true
			}
			var name string
			switch asserted := assertion.Type.(type) {
			case *ast.Ident:
				name = asserted.Name
			case *ast.SelectorExpr:
				name = asserted.Sel.Name
			}
			if forbidden[name] {
				t.Errorf("%s dynamically discovers execution capability %s at %s", path, name, fileSet.Position(assertion.Pos()))
			}
			return true
		})
	}
}

func TestConversationHarnessConfigurationIsCompiledBeforeRuntimePublication(t *testing.T) {
	assemblyPath := filepath.Join("..", "application", "conversation_service_assembly.go")
	assemblyRaw, err := os.ReadFile(assemblyPath)
	if err != nil {
		t.Fatal(err)
	}
	assemblySource := string(assemblyRaw)
	loader := strings.Index(assemblySource, "newConversationHarnessConfigLoader().Load(options)")
	configCompiler := strings.Index(assemblySource, "newConversationHarnessConfigCompiler().Compile(rawConfig")
	if loader < 0 || configCompiler < 0 || loader > configCompiler {
		t.Fatalf("Conversation configuration assembly does not preserve Loader -> Config Compiler: loader=%d config=%d", loader, configCompiler)
	}
	servicePath := filepath.Join("..", "application", "conversation_service.go")
	serviceRaw, err := os.ReadFile(servicePath)
	if err != nil {
		t.Fatal(err)
	}
	serviceSource := string(serviceRaw)
	configuration := strings.Index(serviceSource, "compileConversationServiceConfiguration(")
	specCompiler := strings.Index(serviceSource, "newConversationHarnessSpecCompiler().Compile(service)")
	maintenance := strings.Index(serviceSource, "newConversationMaintenanceRuntime(ctx, service)")
	if configuration < 0 || specCompiler < 0 || maintenance < 0 || configuration > specCompiler || specCompiler > maintenance {
		t.Fatalf("Conversation startup order does not preserve Config Compiler -> HarnessSpec Compiler -> Runtime publication: config=%d spec=%d runtime=%d", configuration, specCompiler, maintenance)
	}
	if strings.Count(serviceSource, "service.harnessSpec =") != 1 {
		t.Fatalf("Conversation HarnessSpec has %d mutation sites; want exactly startup publication", strings.Count(serviceSource, "service.harnessSpec ="))
	}
}

func TestHarnessSpecCompilerDoesNotResolveItemsThroughSingleItemCalls(t *testing.T) {
	path := filepath.Join("..", "harness", "spec.go")
	fileSet := token.NewFileSet()
	file, err := parser.ParseFile(fileSet, path, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, declaration := range file.Decls {
		function, ok := declaration.(*ast.FuncDecl)
		if !ok || function.Name.Name != "Compile" || function.Body == nil {
			continue
		}
		ast.Inspect(function.Body, func(node ast.Node) bool {
			loop, ok := node.(*ast.RangeStmt)
			if !ok {
				return true
			}
			ast.Inspect(loop.Body, func(child ast.Node) bool {
				call, ok := child.(*ast.CallExpr)
				if !ok {
					return true
				}
				selector, ok := call.Fun.(*ast.SelectorExpr)
				if ok && selector.Sel.Name == "Resolve" {
					t.Errorf("HarnessSpec Compile loops over single-item Resolve at %s", fileSet.Position(call.Pos()))
				}
				return true
			})
			return true
		})
	}
}

func TestConversationEffectAssemblyUsesBatchHandlerCompilersOnly(t *testing.T) {
	path := filepath.Join("..", "application", "conversation_effect_registry.go")
	fileSet := token.NewFileSet()
	file, err := parser.ParseFile(fileSet, path, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	forbidden := map[string]bool{
		"NewToolEffectHandler":     true,
		"NewCodingEffectHandler":   true,
		"NewModelEffectHandler":    true,
		"conversationModelControl": true,
	}
	required := map[string]bool{
		"NewToolEffectHandlers":   false,
		"NewCodingEffectHandlers": false,
		"NewModelEffectHandlers":  false,
	}
	found := false
	for _, declaration := range file.Decls {
		function, ok := declaration.(*ast.FuncDecl)
		if !ok || function.Name.Name != "assembleConversationEffectRuntime" || function.Body == nil {
			continue
		}
		found = true
		ast.Inspect(function.Body, func(node ast.Node) bool {
			call, ok := node.(*ast.CallExpr)
			if !ok {
				return true
			}
			var name string
			switch called := call.Fun.(type) {
			case *ast.Ident:
				name = called.Name
			case *ast.SelectorExpr:
				name = called.Sel.Name
			}
			if forbidden[name] {
				t.Errorf("Conversation Effect assembly calls single-item compiler %s at %s", name, fileSet.Position(call.Pos()))
			}
			if _, ok := required[name]; ok {
				required[name] = true
			}
			return true
		})
	}
	if !found {
		t.Fatal("assembleConversationEffectRuntime was not found")
	}
	for name, present := range required {
		if !present {
			t.Errorf("Conversation Effect assembly does not call batch compiler %s", name)
		}
	}
}

func TestConversationModelSelectionCannotBypassCompiledRouter(t *testing.T) {
	path := filepath.Join("..", "application", "conversation_models.go")
	fileSet := token.NewFileSet()
	file, err := parser.ParseFile(fileSet, path, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, declaration := range file.Decls {
		function, ok := declaration.(*ast.FuncDecl)
		if !ok || function.Name.Name != "resolveConversationModelSelectionWithRequirements" || function.Body == nil {
			continue
		}
		found = true
		ast.Inspect(function.Body, func(node ast.Node) bool {
			call, ok := node.(*ast.CallExpr)
			if !ok {
				return true
			}
			selector, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			switch selector.Sel.Name {
			case "conversationModelDescriptor", "conversationModelByKey", "ConversationModelCapabilities", "ConversationModelIdentity":
				t.Errorf("Model selection dynamically discovers %s instead of using the compiled router at %s", selector.Sel.Name, fileSet.Position(call.Pos()))
			}
			return true
		})
	}
	if !found {
		t.Fatal("resolveConversationModelSelectionWithRequirements was not found")
	}
}

func TestHarnessBatchCommitDoesNotCallSingleCommit(t *testing.T) {
	path := filepath.Join("..", "infrastructure", "persistence", "database", "agent", "harness_commit_store.go")
	fileSet := token.NewFileSet()
	file, err := parser.ParseFile(fileSet, path, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, declaration := range file.Decls {
		function, ok := declaration.(*ast.FuncDecl)
		if !ok || function.Name.Name != "CommitDecisionBatch" || function.Body == nil {
			continue
		}
		found = true
		ast.Inspect(function.Body, func(node ast.Node) bool {
			call, ok := node.(*ast.CallExpr)
			if !ok {
				return true
			}
			selector, ok := call.Fun.(*ast.SelectorExpr)
			if ok && selector.Sel.Name == "CommitDecision" {
				t.Errorf("CommitDecisionBatch calls the single-item commit method at %s", fileSet.Position(call.Pos()))
			}
			return true
		})
	}
	if !found {
		t.Fatal("HarnessCommitStore.CommitDecisionBatch was not found")
	}
}

func TestConversationRunProgressBatchCannotRegressToSingleEventWrites(t *testing.T) {
	storePath := filepath.Join("..", "infrastructure", "persistence", "database", "agent", "conversation_run_store.go")
	fileSet := token.NewFileSet()
	storeFile, err := parser.ParseFile(fileSet, storePath, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, declaration := range storeFile.Decls {
		function, ok := declaration.(*ast.FuncDecl)
		if !ok || function.Name.Name != "AppendConversationRunProgressBatch" || function.Body == nil {
			continue
		}
		found = true
		ast.Inspect(function.Body, func(node ast.Node) bool {
			call, ok := node.(*ast.CallExpr)
			if !ok {
				return true
			}
			selector, ok := call.Fun.(*ast.SelectorExpr)
			if ok && selector.Sel.Name == "AppendEvent" {
				t.Errorf("Run progress batch calls the single-event method at %s", fileSet.Position(call.Pos()))
			}
			return true
		})
	}
	if !found {
		t.Fatal("ConversationStore.AppendConversationRunProgressBatch was not found")
	}

	applicationPath := filepath.Join("..", "application", "conversation_run_plan.go")
	applicationFile, err := parser.ParseFile(fileSet, applicationPath, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	ast.Inspect(applicationFile, func(node ast.Node) bool {
		literal, ok := node.(*ast.BasicLit)
		if ok && literal.Kind == token.STRING && literal.Value == `"run.progress"` {
			t.Errorf("Run Plan application bypasses its typed progress batch at %s", fileSet.Position(literal.Pos()))
		}
		return true
	})
}

func TestConversationHardBudgetHasNoSecondMutableRepositoryPath(t *testing.T) {
	forbidden := []string{
		"ReserveConversationWorkStep",
		"StartConversationWorkStep",
		"ReleaseConversationWorkStep",
		"completeConversationWorkStep",
		"ConversationWorkBudgetRepository",
		"ConversationWorkAccountingRepository",
	}
	targets := []string{
		filepath.Join("..", "application"),
		filepath.Join("..", "infrastructure", "persistence", "database", "agent"),
	}
	for _, root := range targets {
		walkArchitectureGoFiles(t, root, false, func(path string, _ *ast.File) {
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			for _, name := range forbidden {
				if strings.Contains(string(raw), name) {
					t.Errorf("%s reintroduces mutable Conversation hard-budget path %s outside the Harness Effect projection", path, name)
				}
			}
		})
	}
}

func TestTaskExecutionDoesNotDiscardCleanupOrEncodingErrors(t *testing.T) {
	targets := []string{
		filepath.Join("..", "application"),
		filepath.Join("..", "enterprise", "task"),
		filepath.Join("..", "infrastructure", "persistence", "database", "agent"),
	}
	for _, root := range targets {
		walkArchitectureGoFiles(t, root, false, func(path string, file *ast.File) {
			base := filepath.Base(path)
			if strings.Contains(path, string(filepath.Separator)+"application"+string(filepath.Separator)) && !strings.HasPrefix(base, "task_") && base != "proposal_service.go" && base != "interactive_execution_service.go" {
				return
			}
			if strings.Contains(path, string(filepath.Separator)+"agent"+string(filepath.Separator)) && !strings.HasPrefix(base, "agent_task_") && base != "agent_tool_call_store.go" && base != "task_harness_commit_store.go" {
				return
			}
			ast.Inspect(file, func(node ast.Node) bool {
				assignment, ok := node.(*ast.AssignStmt)
				if !ok {
					return true
				}
				if len(assignment.Rhs) != 1 {
					return true
				}
				call, ok := assignment.Rhs[0].(*ast.CallExpr)
				if !ok {
					return true
				}
				selector, ok := call.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				blankAt := func(index int) bool {
					if index < 0 || index >= len(assignment.Lhs) {
						return false
					}
					identifier, ok := assignment.Lhs[index].(*ast.Ident)
					return ok && identifier.Name == "_"
				}
				discardsError := (selector.Sel.Name == "Close" || selector.Sel.Name == "Rollback") && blankAt(0) || selector.Sel.Name == "Marshal" && blankAt(1)
				if discardsError {
					t.Errorf("Task execution discards %s error at %s", selector.Sel.Name, path)
				}
				return true
			})
		})
	}
}

func TestTaskValueSnapshotDoesNotOwnAttemptHistory(t *testing.T) {
	path := filepath.Join("..", "infrastructure", "persistence", "database", "agent", "agent_task_value_snapshot.go")
	fileSet := token.NewFileSet()
	file, err := parser.ParseFile(fileSet, path, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, declaration := range file.Decls {
		generic, ok := declaration.(*ast.GenDecl)
		if !ok || generic.Tok != token.TYPE {
			continue
		}
		for _, specification := range generic.Specs {
			typeSpec, ok := specification.(*ast.TypeSpec)
			if !ok || typeSpec.Name.Name != "agentTaskValueSnapshot" {
				continue
			}
			found = true
			structure, ok := typeSpec.Type.(*ast.StructType)
			if !ok {
				t.Fatal("agentTaskValueSnapshot is not a struct")
			}
			for _, field := range structure.Fields.List {
				for _, name := range field.Names {
					if name.Name == "Attempts" || name.Name == "Operations" || name.Name == "ManualOverrides" {
						t.Errorf("Task value snapshot owns canonical ledger history %q at %s", name.Name, fileSet.Position(field.Pos()))
					}
				}
			}
		}
	}
	if !found {
		t.Fatal("agentTaskValueSnapshot was not found")
	}
}

func TestTaskValueSnapshotClearsCanonicalEffectAndToolFacts(t *testing.T) {
	path := filepath.Join("..", "infrastructure", "persistence", "database", "agent", "agent_task_value_snapshot.go")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	source := string(raw)
	for _, assignment := range []string{"evidence.ToolInvocationRefs = nil", "evidence.ToolInvocations = nil", "evidence.Usage = nil", "evidence.Authorization = nil", "evidence.AuditRefs = nil", "evidence.Memory = nil"} {
		if !strings.Contains(source, assignment) {
			t.Errorf("Task value snapshot does not clear canonical Effect/Tool fact %q", assignment)
		}
	}
}

func TestExternalAgentTaskListUsesPhysicalBatchQuery(t *testing.T) {
	path := filepath.Join("..", "infrastructure", "persistence", "database", "agent", "conversation_external_agent_store.go")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	source := string(raw)
	for _, forbidden := range []string{"for offset :=", ".Offset(", ".Limit(64)"} {
		if strings.Contains(source, forbidden) {
			t.Errorf("External Agent Task list regressed to paged JSON filtering via %q", forbidden)
		}
	}
	for _, required := range []string{`query.Equal("agent_id", agentID)`, `query.Equal("agent_external", 1)`, `query.Equal("external_execution_present", 1)`, ".Limit(limit + 1)"} {
		if !strings.Contains(source, required) {
			t.Errorf("External Agent Task list is missing physical batch predicate %q", required)
		}
	}
}

func TestConversationAgentObservationsUsePhysicalLoadAndBatchCoordination(t *testing.T) {
	path := filepath.Join("..", "infrastructure", "persistence", "database", "agent", "conversation_agent_discovery_store.go")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	source := string(raw)
	for _, forbidden := range []string{
		`Columns("payload_json", "lease_expires_at", "owner_key")`,
		`Columns("payload_json", "owner_key")`,
		`s.conversationDelegation(ctx, tx, run.BackgroundTask.DelegationID, a)`,
	} {
		if strings.Contains(source, forbidden) {
			t.Errorf("Conversation Agent observations regressed to JSON/N+1 load via %q", forbidden)
		}
	}
	for _, required := range []string{
		`Columns("conversation_agent_id", "status", "lease_expires_at")`,
		`Columns("agent_id")`,
		`conversationAgentCoordinations(ctx, tx, coordinationIDs, a)`,
	} {
		if !strings.Contains(source, required) {
			t.Errorf("Conversation Agent observations are missing physical batch path %q", required)
		}
	}
}

func TestConversationAgentCapacityUsesPhysicalCount(t *testing.T) {
	path := filepath.Join("..", "infrastructure", "persistence", "database", "agent", "conversation_collaboration_control_store.go")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	source := string(raw)
	if strings.Contains(source, `agentRunTable).Columns("payload_json")`) {
		t.Fatal("Conversation Agent capacity regressed to loading and decoding active Run JSON")
	}
	for _, required := range []string{`query.Project(query.CountAll())`, `query.Equal("conversation_agent_id", agent.ID)`} {
		if !strings.Contains(source, required) {
			t.Errorf("Conversation Agent capacity is missing physical aggregate %q", required)
		}
	}
}

func TestReadyQueueClaimsUseHotPhysicalRowsBeforeColdPayloads(t *testing.T) {
	base := filepath.Join("..", "infrastructure", "persistence", "database", "agent")
	files := map[string][]string{
		"conversation_ready_queue.go":      {"conversationClaimCandidateColumns", "applyRunReadyQueueFairness", `query.LessThanOrEqual("ready_at"`, "conversationClaimCapacityPredicate"},
		"agent_task_claim_store.go":        {"runClaimCandidateColumns", "agentTaskClaimUpdate", "claimAgentTaskCandidate"},
		"agent_interactive_claim_store.go": {"runClaimCandidateColumns", "interactiveRunEligiblePredicate", "scanRunClaimCandidate"},
	}
	for name, required := range files {
		raw, err := os.ReadFile(filepath.Join(base, name))
		if err != nil {
			t.Fatal(err)
		}
		source := string(raw)
		for _, fragment := range required {
			if !strings.Contains(source, fragment) {
				t.Errorf("%s is missing lightweight Ready Queue path %q", name, fragment)
			}
		}
		for _, forbidden := range []string{".Offset(", "claimPageSize", "physical_digest"} {
			if strings.Contains(source, forbidden) {
				t.Errorf("%s regressed to heavyweight Ready Queue behavior %q", name, forbidden)
			}
		}
	}

	conversation, err := os.ReadFile(filepath.Join(base, "conversation_ready_queue.go"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(conversation), "payload_json") {
		t.Fatal("Conversation Ready Queue candidate query reads payload_json")
	}
	for _, name := range []string{"agent_task_value_snapshot.go", "interactive_run_value_snapshot.go"} {
		raw, err := os.ReadFile(filepath.Join(base, name))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), "PhysicalDigest") || strings.Contains(string(raw), "physical_digest") {
			t.Errorf("%s still makes cold JSON own a digest of mutable hot fields", name)
		}
	}
}

func TestReadyQueueFairnessStaysPhysicalAndBounded(t *testing.T) {
	base := filepath.Join("..", "infrastructure", "persistence", "database", "agent")
	readyRaw, err := os.ReadFile(filepath.Join(base, "run_ready_queue.go"))
	if err != nil {
		t.Fatal(err)
	}
	ready := string(readyRaw)
	for _, required := range []string{
		`query.QualifiedColumn(runReadyQueueTenantAlias, "last_sequence")`, `query.QualifiedColumn(runReadyQueueSubjectAlias, "last_sequence")`,
		`query.QualifiedColumn(runReadyQueueCandidateAlias, "ready_at")`, `query.QualifiedColumn(runReadyQueueCandidateAlias, "created_at")`,
		`runReadyQueueFIFOOrder`, `agentRunSchedulerClockTable`, `agentRunSchedulerScopeTable`, `OnConflictDoUpdate`,
	} {
		if !strings.Contains(ready, required) {
			t.Errorf("Ready Queue Scheduler is missing bounded physical fairness path %q", required)
		}
	}
	for _, forbidden := range []string{"payload_json", `SetExpression("priority"`, `Set("priority_aged_at"`} {
		if strings.Contains(ready, forbidden) {
			t.Errorf("Ready Queue fairness regressed to queue-wide Run rewrite %q", forbidden)
		}
	}

	taskRaw, err := os.ReadFile(filepath.Join(base, "agent_task_run_system_store.go"))
	if err != nil {
		t.Fatal(err)
	}
	task := string(taskRaw)
	for _, required := range []string{"selectNextAgentTaskTenant", "sharedworkerscope.TableName", "query.ExistsSubquery", "selectAgentTaskClaimCandidate"} {
		if !strings.Contains(task, required) {
			t.Errorf("Task system Ready Queue is missing scope-first global claim path %q", required)
		}
	}
	for _, forbidden := range []string{"fairAgentRuns", "sampleLimit", "limit*4"} {
		if strings.Contains(task, forbidden) {
			t.Errorf("Task worker still uses sampled in-memory pseudo-fairness %q", forbidden)
		}
	}
}

func TestConversationRunHotExecutionProjectionStaysOutOfColdJSON(t *testing.T) {
	path := filepath.Join("..", "infrastructure", "persistence", "database", "agent", "conversation_run_store.go")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	source := string(raw)
	for _, physical := range []string{"conversation_draft_text", "conversation_draft_bytes", "conversation_draft_message_id", "conversation_draft_message_seq", "conversation_model", "conversation_eligible_at"} {
		if !strings.Contains(source, physical) {
			t.Errorf("Conversation Run is missing hot physical projection %q", physical)
		}
	}
	for _, coldTag := range []string{"`json:\"draft_text,omitempty\"`", "`json:\"draft_bytes\"`", "`json:\"draft_message_id,omitempty\"`", "`json:\"draft_message_seq,omitempty\"`", "`json:\"model,omitempty\"`", "`json:\"_domainry_eligible_at,omitempty\"`"} {
		if strings.Contains(source, coldTag) {
			t.Errorf("Conversation Run cold payload still owns hot field %q", coldTag)
		}
	}
}

func TestEffectDispatcherUsesTypedResourcePoolsBeforeHandlers(t *testing.T) {
	base := filepath.Join("..", "execution")
	resourceRaw, err := os.ReadFile(filepath.Join(base, "effect_resource_pool.go"))
	if err != nil {
		t.Fatal(err)
	}
	resource := string(resourceRaw)
	for _, required := range []string{"EffectResourceModel", "EffectResourceReadTool", "EffectResourceWriteTool", "EffectResourceCode", "EffectResourceInteraction", "acquireGroups", "FailureClassRetryable"} {
		if !strings.Contains(resource, required) {
			t.Errorf("Effect resource isolation is missing %q", required)
		}
	}
	dispatcherRaw, err := os.ReadFile(filepath.Join(base, "effect_dispatcher.go"))
	if err != nil {
		t.Fatal(err)
	}
	dispatcher := string(dispatcherRaw)
	acquire := strings.Index(dispatcher, "dispatcher.resources.acquireGroups(descriptors)")
	execute := strings.Index(dispatcher, "invokeEffectHandlerWithEvidence(")
	if acquire < 0 || execute < 0 || acquire > execute {
		t.Fatal("Effect resource admission does not complete before the first Handler execution")
	}
}

func TestEffectSecurityBoundaryIsFrozenPhysicalAndSupervised(t *testing.T) {
	preparedRaw, err := os.ReadFile(filepath.Join("..", "harness", "prepared_effect.go"))
	if err != nil {
		t.Fatal(err)
	}
	prepared := string(preparedRaw)
	for _, required := range []string{"EffectExecutionBoundary", "TimeoutMilliseconds", "MaxInputBytes", "MaxAuthorizationBytes", "MaxPlanBytes", "MaxResultBytes", "CPUTimeMilliseconds", "MemoryBytes", "FilesystemPolicy", "NetworkPolicy"} {
		if !strings.Contains(prepared, required) {
			t.Errorf("immutable Effect execution boundary is missing %q", required)
		}
	}
	boundaryRaw, err := os.ReadFile(filepath.Join("..", "execution", "effect_handler_boundary.go"))
	if err != nil {
		t.Fatal(err)
	}
	boundary := string(boundaryRaw)
	for _, required := range []string{"context.WithTimeout", "recover()", "defer permit.release()", "authorizationContainsCredentialMaterial", "ErrEffectBoundaryExceeded", "ErrEffectHandlerPanic"} {
		if !strings.Contains(boundary, required) {
			t.Errorf("supervised Effect Handler boundary is missing %q", required)
		}
	}
	schemaRaw, err := os.ReadFile(filepath.Join("..", "infrastructure", "persistence", "database", "agent", "schema.go"))
	if err != nil {
		t.Fatal(err)
	}
	schema := string(schemaRaw)
	for _, required := range []string{"resource_pool", "resource_class", "execution_timeout_ms", "max_input_bytes", "max_authorization_bytes", "max_plan_bytes", "max_result_bytes", "cpu_time_limit_ms", "memory_limit_bytes", "filesystem_policy", "network_policy", "authorization_contract", "authorization_version", "authorization_digest", "authorization_bytes", "result_bytes"} {
		if !strings.Contains(schema, required) {
			t.Errorf("physical Effect control projection is missing %q", required)
		}
	}
}

func TestCodeAndExternalHTTPPoliciesFailClosed(t *testing.T) {
	for _, path := range []string{
		filepath.Join("..", "enterprise", "conversation", "code_effect_handler.go"),
		filepath.Join("..", "enterprise", "conversation", "coding_effect_handler.go"),
	} {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		source := string(raw)
		for _, required := range []string{"EffectResourcePoolCode", "EffectNetworkNone"} {
			if !strings.Contains(source, required) {
				t.Errorf("restricted Code/Coding policy %s is missing %q", path, required)
			}
		}
	}
	for _, path := range []string{
		filepath.Join("..", "adapters", "model", "http_policy.go"),
		filepath.Join("..", "assembly", "saas", "factory.go"),
	} {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(raw), "CheckRedirect") || !strings.Contains(string(raw), "http.ErrUseLastResponse") {
			t.Errorf("credentialed external Adapter %s can follow redirects", path)
		}
	}
}

func TestConversationExecutionSnapshotDoesNotReadStepsOneByOne(t *testing.T) {
	path := filepath.Join("..", "infrastructure", "persistence", "database", "agent", "conversation_sources_store.go")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	source := string(raw)
	if strings.Contains(source, `s.readFrozenExecutionStep(ctx, tx`) {
		t.Fatal("Conversation execution snapshot regressed to one Store read per step")
	}
	if !strings.Contains(source, `s.readFrozenExecutionSteps(ctx, tx, claim, stepPredicate)`) {
		t.Fatal("Conversation execution snapshot is missing the fixed-stage batch reader")
	}
}

func TestExecutionDelegationListDoesNotReadDelegationsOneByOne(t *testing.T) {
	path := filepath.Join("..", "infrastructure", "persistence", "database", "agent", "conversation_delegation_subjects_store.go")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	source := string(raw)
	start := strings.Index(source, "func (s *ConversationStore) executionDelegationsFrom")
	if start < 0 {
		t.Fatal("executionDelegationsFrom boundary was not found")
	}
	end := strings.Index(source[start:], "func (s *ConversationStore) delegationExecutionAuthority")
	if end < 0 {
		t.Fatal("executionDelegationsFrom boundary was not found")
	}
	body := source[start : start+end]
	if strings.Contains(body, "s.executionDelegation(") {
		t.Fatal("execution Delegation list regressed to one repository call per ID")
	}
	if strings.Count(body, "QueryContext(") != 2 {
		t.Fatalf("execution Delegation list must use exactly two collection queries, source has %d", strings.Count(body, "QueryContext("))
	}
}

func TestParticipantDelegationListDoesNotReadDelegationsOneByOne(t *testing.T) {
	path := filepath.Join("..", "infrastructure", "persistence", "database", "agent", "conversation_participants_store.go")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	source := string(raw)
	start := strings.Index(source, "func (s *ConversationStore) participantDelegationsFrom")
	if start < 0 {
		t.Fatal("participantDelegationsFrom boundary was not found")
	}
	end := strings.Index(source[start:], "func validParticipantInputs")
	if end < 0 {
		t.Fatal("participantDelegationsFrom end boundary was not found")
	}
	body := source[start : start+end]
	if strings.Contains(body, "s.participantDelegation(") {
		t.Fatal("Participant Delegation list regressed to one repository call per grant")
	}
	if strings.Count(body, "QueryContext(") != 2 {
		t.Fatalf("Participant Delegation list must use exactly two collection queries, source has %d", strings.Count(body, "QueryContext("))
	}
}

func TestSharingAndParticipantGrantsUseBatchPersistence(t *testing.T) {
	sharingPath := filepath.Join("..", "infrastructure", "persistence", "database", "agent", "conversation_agent_sharing_store.go")
	sharingRaw, err := os.ReadFile(sharingPath)
	if err != nil {
		t.Fatal(err)
	}
	sharing := string(sharingRaw)
	if strings.Contains(sharing, `count, err := s.visibleConversationAgentCount(ctx, tx, viewer)`) {
		t.Fatal("Agent sharing regressed to a capacity query per viewer")
	}
	for _, required := range []string{`visibleConversationAgentCounts(ctx, tx, ownerValues)`, `insert.Values(conversationPeerLinkKindUseGrant`} {
		if !strings.Contains(sharing, required) {
			t.Errorf("Agent sharing is missing batch stage %q", required)
		}
	}

	participantPath := filepath.Join("..", "infrastructure", "persistence", "database", "agent", "conversation_participants_store.go")
	participantRaw, err := os.ReadFile(participantPath)
	if err != nil {
		t.Fatal(err)
	}
	participant := string(participantRaw)
	if !strings.Contains(participant, `insert.Values(conversationPeerLinkKindParticipant`) {
		t.Fatal("Delegation Participant grants are not compiled into one multi-row insert")
	}
}

func TestPeerDeliveryStateUsesCaseBatchUpdates(t *testing.T) {
	path := filepath.Join("..", "infrastructure", "persistence", "database", "agent", "conversation_peer_delivery_store.go")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	source := string(raw)
	if strings.Contains(source, `for _, m := range items`) {
		t.Fatal("peer delivery state regressed to one UPDATE per message")
	}
	if strings.Contains(source, `Columns("message_id", "payload_json")`) || strings.Contains(source, `Columns("payload_json")`) {
		t.Fatal("peer delivery state regressed to decoding JSON for lifecycle or equivalent-question selection")
	}
	for _, required := range []string{`SetExpression("answered_by_id", answeredBy.Else(query.Column("answered_by_id")))`, `query.Equal("question_match_key", questionMatchKey)`, `s.answerPeerMessages(ctx, tx`, `Set("delivery_status", peerMessageDeliverySuperseded)`} {
		if !strings.Contains(source, required) {
			t.Errorf("peer delivery state is missing physical batch path %q", required)
		}
	}
}

func TestCapabilityFeedbackBatchDoesNotLoopOverSingleQueries(t *testing.T) {
	path := filepath.Join("..", "infrastructure", "persistence", "database", "agent", "conversation_improvement_store.go")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	source := string(raw)
	if strings.Contains(source, "conversationHash(") {
		t.Fatal("Capability Improvement persistence regressed to a generic hash that can discard JSON encoding errors")
	}
	for _, discardedDecode := range []string{"if unmarshalDurableJSON", "|| unmarshalDurableJSON"} {
		if strings.Contains(source, discardedDecode) {
			t.Fatalf("Capability Improvement persistence discards a durable JSON decode error through %q", discardedDecode)
		}
	}
	fileSet := token.NewFileSet()
	file, err := parser.ParseFile(fileSet, path, raw, 0)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, declaration := range file.Decls {
		function, ok := declaration.(*ast.FuncDecl)
		if !ok || function.Name.Name != "ConversationCapabilityFeedbacks" || function.Body == nil {
			continue
		}
		found = true
		ast.Inspect(function.Body, func(node ast.Node) bool {
			var body *ast.BlockStmt
			switch loop := node.(type) {
			case *ast.ForStmt:
				body = loop.Body
			case *ast.RangeStmt:
				body = loop.Body
			default:
				return true
			}
			ast.Inspect(body, func(loopNode ast.Node) bool {
				call, callOK := loopNode.(*ast.CallExpr)
				if !callOK {
					return true
				}
				selector, selectorOK := call.Fun.(*ast.SelectorExpr)
				if selectorOK && (selector.Sel.Name == "QueryRowContext" || selector.Sel.Name == "QueryContext" || selector.Sel.Name == "ExecContext") {
					t.Errorf("Capability feedback batch performs %s inside a loop at %s", selector.Sel.Name, fileSet.Position(call.Pos()))
				}
				return true
			})
			return true
		})
	}
	if !found {
		t.Fatal("ConversationCapabilityFeedbacks was not found")
	}
}

func TestConversationPersistenceDoesNotUseGenericJSONHash(t *testing.T) {
	directory := filepath.Join("..", "infrastructure", "persistence", "database", "agent")
	entries, err := os.ReadDir(directory)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") || strings.HasSuffix(entry.Name(), "_test.go") {
			continue
		}
		path := filepath.Join(directory, entry.Name())
		raw, readErr := os.ReadFile(path)
		if readErr != nil {
			t.Fatal(readErr)
		}
		if strings.Contains(string(raw), "conversationHash(") {
			t.Errorf("%s uses the removed generic JSON hash instead of an infallible typed hash or an explicit error-returning hash", entry.Name())
		}
	}
}

func TestMemoryCandidateDeliveryCannotBypassEffectBoundaryOrEmulateBatch(t *testing.T) {
	for _, path := range []string{
		filepath.Join("..", "application", "task_claim_outcome.go"),
		filepath.Join("..", "application", "run_execution_sources.go"),
	} {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		source := string(raw)
		for _, bypass := range []string{".SubmitCandidates(", ".SubmitMemoryCandidates("} {
			if strings.Contains(source, bypass) {
				t.Errorf("%s bypasses the durable Memory Candidate Effect through %q", path, bypass)
			}
		}
	}

	path := filepath.Join("..", "enterprise", "memory", "candidate_sink.go")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	source := string(raw)
	guard := "case len(request.Candidates) != 1:"
	rank := "semanticConflict(ctx, provider.ranker"
	guardAt, rankAt := strings.Index(source, guard), strings.Index(source, rank)
	if guardAt < 0 || rankAt < 0 || guardAt > rankAt || !strings.Contains(source, "semantic_conflict_check_batch_unavailable") {
		t.Fatal("Personal Memory Candidate Sink can regress to N singular semantic calls for one candidate collection")
	}

	path = filepath.Join("..", "application", "conversation_memory_candidates.go")
	file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, declaration := range file.Decls {
		function, ok := declaration.(*ast.FuncDecl)
		if !ok || function.Name.Name != "recoverConversationMemoryCandidates" || function.Body == nil {
			continue
		}
		found = true
		ast.Inspect(function.Body, func(node ast.Node) bool {
			call, ok := node.(*ast.CallExpr)
			if !ok {
				return true
			}
			selector, ok := call.Fun.(*ast.SelectorExpr)
			if ok && (selector.Sel.Name == "submitConversationMemoryCandidates" || selector.Sel.Name == "SubmitMemoryCandidates" || selector.Sel.Name == "SubmitCandidates") {
				t.Errorf("Conversation Memory recovery bypasses the durable Effect receipt through %s", selector.Sel.Name)
			}
			return true
		})
	}
	if !found {
		t.Fatal("recoverConversationMemoryCandidates was not found")
	}
}

func TestConversationAndTaskMemoryUseSharedPipeline(t *testing.T) {
	for _, path := range []string{
		filepath.Join("..", "application", "conversation_memory.go"),
		filepath.Join("..", "application", "task_memory.go"),
	} {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		source := string(raw)
		if !strings.Contains(source, "resolveMemorySnapshotWithHarness(") {
			t.Errorf("%s does not delegate snapshot resolution to the shared Memory Pipeline adapter", path)
		}
		for _, duplicate := range []string{
			"execution.NewMemoryPipeline(",
			"selectMemory(",
			"scoreMemoryItem(",
			"gateMemoryItem(",
			".RankMemoryContext(",
		} {
			if strings.Contains(source, duplicate) {
				t.Errorf("%s reimplements shared Memory Pipeline behavior through %q", path, duplicate)
			}
		}
	}

	sharedPath := filepath.Join("..", "application", "memory_harness_adapter.go")
	raw, err := os.ReadFile(sharedPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "execution.NewMemoryPipeline(") {
		t.Fatal("shared Memory SDK adapter no longer delegates to execution.MemoryPipeline")
	}
}

func TestHarnessMemoryDoesNotOwnEnterpriseProductSemantics(t *testing.T) {
	paths := []string{
		filepath.Join("..", "harness", "memory.go"),
		filepath.Join("..", "harness", "memory_context_contributor.go"),
		filepath.Join("..", "harness", "ports", "memory.go"),
		filepath.Join("..", "execution", "memory_pipeline.go"),
	}
	forbidden := []string{
		"domainry-agent-sdk",
		"ConversationMemoryScope",
		"AgentMemoryProvider",
		"AgentMemoryConsumer",
		"TenantID",
		"ProjectID",
		"ConversationID",
		"TaskID",
		"Artifact",
		"Feedback",
	}
	for _, path := range paths {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, productSemantic := range forbidden {
			if strings.Contains(string(raw), productSemantic) {
				t.Errorf("%s owns Enterprise Memory semantic %q", path, productSemantic)
			}
		}
	}
}

func TestExternalAgentAcknowledgementDoesNotLoopOverSingleQueries(t *testing.T) {
	path := filepath.Join("..", "infrastructure", "persistence", "database", "agent", "conversation_external_agent_store.go")
	fileSet := token.NewFileSet()
	file, err := parser.ParseFile(fileSet, path, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, declaration := range file.Decls {
		function, ok := declaration.(*ast.FuncDecl)
		if !ok || function.Name.Name != "acknowledgeExternalMessages" || function.Body == nil {
			continue
		}
		found = true
		ast.Inspect(function.Body, func(node ast.Node) bool {
			var body *ast.BlockStmt
			switch loop := node.(type) {
			case *ast.ForStmt:
				body = loop.Body
			case *ast.RangeStmt:
				body = loop.Body
			default:
				return true
			}
			ast.Inspect(body, func(loopNode ast.Node) bool {
				call, callOK := loopNode.(*ast.CallExpr)
				if !callOK {
					return true
				}
				selector, selectorOK := call.Fun.(*ast.SelectorExpr)
				if selectorOK && (selector.Sel.Name == "QueryRowContext" || selector.Sel.Name == "QueryContext" || selector.Sel.Name == "ExecContext") {
					t.Errorf("External Agent acknowledgement performs %s inside a loop at %s", selector.Sel.Name, fileSet.Position(call.Pos()))
				}
				return true
			})
			return true
		})
	}
	if !found {
		t.Fatal("acknowledgeExternalMessages was not found")
	}
}

func TestHarnessLifecycleStatesCannotBeReconstructedOutsideHarness(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	harnessRoot := filepath.Join(root, "internal", "harness")
	stateTypes := map[string]bool{
		"RunState": true, "StepState": true, "AttemptState": true, "EffectState": true, "WaitState": true,
	}
	walkArchitectureGoFiles(t, filepath.Join(root, "internal"), false, func(path string, file *ast.File) {
		if path == harnessRoot || strings.HasPrefix(path, harnessRoot+string(filepath.Separator)) {
			return
		}
		harnessAliases := map[string]bool{}
		for _, spec := range file.Imports {
			imported, unquoteErr := strconv.Unquote(spec.Path.Value)
			if unquoteErr != nil || imported != agentModulePath+"/internal/harness" {
				continue
			}
			alias := "harness"
			if spec.Name != nil {
				alias = spec.Name.Name
			}
			if alias != "." && alias != "_" {
				harnessAliases[alias] = true
			}
		}
		ast.Inspect(file, func(node ast.Node) bool {
			switch typed := node.(type) {
			case *ast.CallExpr:
				selector, ok := typed.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				if owner, ok := selector.X.(*ast.Ident); ok && harnessAliases[owner.Name] && stateTypes[selector.Sel.Name] {
					t.Errorf("%s reconstructs Harness %s outside its owner package", path, selector.Sel.Name)
				}
			case *ast.SelectorExpr:
				if typed.Sel.Name == "CanTransition" {
					t.Errorf("%s performs a lifecycle transition outside the Harness Kernel", path)
				}
			}
			return true
		})
	})
}

func TestConversationServiceIsFacadeOverBoundDomainUseCases(t *testing.T) {
	applicationRoot := filepath.Join("..", "application")
	componentLimits := map[string]int{
		"conversationAgentUseCases":         96,
		"conversationArtifactUseCases":      96,
		"conversationCollaborationUseCases": 96,
		"conversationContentUseCases":       96,
		"conversationContextUseCases":       96,
		"conversationExecutionUseCases":     96,
		"conversationModelUseCases":         96,
		"conversationTaskUseCases":          96,
		"conversationToolUseCases":          96,
	}
	methodCounts := make(map[string]int, len(componentLimits)+1)
	totalMethods := 0
	foundBinding := false
	walkArchitectureGoFiles(t, applicationRoot, false, func(path string, file *ast.File) {
		ast.Inspect(file, func(node ast.Node) bool {
			switch typed := node.(type) {
			case *ast.FuncDecl:
				if typed.Recv == nil || len(typed.Recv.List) != 1 {
					return true
				}
				receiver := typed.Recv.List[0].Type
				if pointer, ok := receiver.(*ast.StarExpr); ok {
					receiver = pointer.X
				}
				identifier, ok := receiver.(*ast.Ident)
				if !ok {
					return true
				}
				if identifier.Name == "ConversationService" || componentLimits[identifier.Name] > 0 {
					methodCounts[identifier.Name]++
					totalMethods++
				}
			case *ast.CompositeLit:
				if identifier, ok := typed.Type.(*ast.Ident); ok && identifier.Name == "ConversationService" {
					hasState := false
					for _, element := range typed.Elts {
						field, ok := element.(*ast.KeyValueExpr)
						if !ok {
							continue
						}
						key, ok := field.Key.(*ast.Ident)
						if ok && key.Name == "conversationUseCaseState" {
							hasState = true
						}
					}
					if !hasState {
						t.Errorf("%s constructs ConversationService without its compiled shared use-case state", path)
					}
				}
			case *ast.CallExpr:
				selector, ok := typed.Fun.(*ast.SelectorExpr)
				if !ok || selector.Sel.Name != "bindConversationUseCases" {
					return true
				}
				foundBinding = true
			}
			return true
		})
	})
	if !foundBinding {
		t.Error("ConversationService never binds its domain use cases")
	}

	if count := methodCounts["ConversationService"]; count > 48 {
		t.Errorf("ConversationService owns %d methods; facade limit is 48", count)
	}
	for component, limit := range componentLimits {
		count := methodCounts[component]
		if count == 0 {
			t.Errorf("%s owns no behavior", component)
		}
		if count > limit {
			t.Errorf("%s owns %d methods; cohesive component limit is %d", component, count, limit)
		}
	}
	if totalMethods < 350 {
		t.Errorf("only %d Conversation methods remain; domain behavior may have been deleted instead of decomposed", totalMethods)
	}
}

func pureForwardingFunction(function *ast.FuncDecl) bool {
	if function.Body == nil || len(function.Body.List) != 1 {
		return false
	}
	switch statement := function.Body.List[0].(type) {
	case *ast.ExprStmt:
		_, ok := statement.X.(*ast.CallExpr)
		return ok
	case *ast.ReturnStmt:
		if len(statement.Results) != 1 {
			return false
		}
		switch statement.Results[0].(type) {
		case *ast.CallExpr, *ast.SelectorExpr, *ast.Ident:
			return true
		default:
			return false
		}
	default:
		return false
	}
}

func valueSpecOwnsDefinition(spec *ast.ValueSpec) bool {
	if len(spec.Values) == 0 {
		return true
	}
	for _, value := range spec.Values {
		switch value.(type) {
		case *ast.SelectorExpr, *ast.Ident:
			continue
		default:
			return true
		}
	}
	return false
}

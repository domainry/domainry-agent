package application

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestApplicationArchitectureBoundaries(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		path := filepath.Join(".", name)
		file, parseErr := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		if parseErr != nil {
			t.Fatalf("parse %s: %v", path, parseErr)
		}
		for _, imported := range file.Imports {
			importPath, unquoteErr := strconv.Unquote(imported.Path.Value)
			if unquoteErr != nil {
				t.Fatalf("decode import in %s: %v", path, unquoteErr)
			}
			if importPath == "database/sql" || strings.Contains(importPath, "/internal/infrastructure") || strings.Contains(importPath, "/internal/adapters") {
				t.Errorf("Application production file %s depends on adapter/database package %q", path, importPath)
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
			if identifier, ok := selector.X.(*ast.Ident); ok && identifier.Name == "context" {
				t.Errorf("Application production file %s creates context.Background; request/composition context must be injected", path)
			}
			return true
		})
	}
}

func TestConversationRunObjectsDoNotRetainFacade(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "conversation_run_orchestrator.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	objectNames := map[string]bool{
		"conversationRunAdmission":           true,
		"conversationRunEffectSettlement":    true,
		"conversationRunDeliveryCoordinator": true,
		"conversationRunOrchestrator":        true,
	}
	for _, declaration := range file.Decls {
		general, ok := declaration.(*ast.GenDecl)
		if !ok || general.Tok != token.TYPE {
			continue
		}
		for _, specification := range general.Specs {
			typeSpec, ok := specification.(*ast.TypeSpec)
			if !ok || !objectNames[typeSpec.Name.Name] {
				continue
			}
			structure, ok := typeSpec.Type.(*ast.StructType)
			if !ok {
				t.Fatalf("%s must be a struct", typeSpec.Name.Name)
			}
			for _, field := range structure.Fields.List {
				pointer, ok := field.Type.(*ast.StarExpr)
				if !ok {
					continue
				}
				if identifier, ok := pointer.X.(*ast.Ident); ok && identifier.Name == "ConversationService" {
					t.Errorf("%s retains *ConversationService instead of an explicit role dependency", typeSpec.Name.Name)
				}
			}
		}
	}
}

func TestConversationUseCasesDoNotRetainFacadeAndShareOneState(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "conversation_use_cases.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	objectNames := map[string]bool{
		"conversationAgentUseCases":         true,
		"conversationArtifactUseCases":      true,
		"conversationCollaborationUseCases": true,
		"conversationContentUseCases":       true,
		"conversationContextUseCases":       true,
		"conversationExecutionUseCases":     true,
		"conversationModelUseCases":         true,
		"conversationTaskUseCases":          true,
		"conversationToolUseCases":          true,
		"conversationUseCaseGraph":          true,
	}
	found := map[string]bool{}
	for _, declaration := range file.Decls {
		general, ok := declaration.(*ast.GenDecl)
		if !ok || general.Tok != token.TYPE {
			continue
		}
		for _, specification := range general.Specs {
			typeSpec, ok := specification.(*ast.TypeSpec)
			if !ok || !objectNames[typeSpec.Name.Name] {
				continue
			}
			found[typeSpec.Name.Name] = true
			ast.Inspect(typeSpec.Type, func(node ast.Node) bool {
				identifier, ok := node.(*ast.Ident)
				if ok && identifier.Name == "ConversationService" {
					t.Errorf("%s retains ConversationService instead of compiled state and explicit roles", typeSpec.Name.Name)
				}
				return true
			})
		}
	}
	for name := range objectNames {
		if !found[name] {
			t.Errorf("missing architecture object %s", name)
		}
	}

	state := &conversationUseCaseState{}
	service := (&ConversationService{conversationUseCaseState: state}).bindConversationUseCases()
	shared := []*conversationUseCaseState{
		service.conversationUseCaseState,
		service.conversationAgentUseCases.conversationUseCaseState,
		service.conversationArtifactUseCases.conversationUseCaseState,
		service.conversationCollaborationUseCases.conversationUseCaseState,
		service.conversationContentUseCases.conversationUseCaseState,
		service.conversationContextUseCases.conversationUseCaseState,
		service.conversationExecutionUseCases.conversationUseCaseState,
		service.conversationModelUseCases.conversationUseCaseState,
		service.conversationTaskUseCases.conversationUseCaseState,
		service.conversationToolUseCases.conversationUseCaseState,
	}
	for index, candidate := range shared {
		if candidate != state {
			t.Errorf("Conversation use-case state %d is a copy instead of the shared compiled state", index)
		}
	}
}

func TestConversationUseCasesCannotRetainConcreteCompositionGraphOrPeers(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "conversation_use_cases.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, declaration := range file.Decls {
		general, ok := declaration.(*ast.GenDecl)
		if !ok || general.Tok != token.TYPE {
			continue
		}
		for _, specification := range general.Specs {
			typeSpec, ok := specification.(*ast.TypeSpec)
			if !ok || !strings.HasSuffix(typeSpec.Name.Name, "UseCases") {
				continue
			}
			structure, ok := typeSpec.Type.(*ast.StructType)
			if !ok {
				t.Fatalf("%s must remain a struct with explicit state and role ports", typeSpec.Name.Name)
			}
			ast.Inspect(structure, func(node ast.Node) bool {
				identifier, ok := node.(*ast.Ident)
				if !ok {
					return true
				}
				if identifier.Name == "conversationUseCaseGraph" || identifier.Name != typeSpec.Name.Name && strings.HasPrefix(identifier.Name, "conversation") && strings.HasSuffix(identifier.Name, "UseCases") {
					t.Errorf("%s retains concrete composition object %s instead of a role-specific dependency interface", typeSpec.Name.Name, identifier.Name)
				}
				return true
			})
		}
	}
}

func TestConversationExecutionUseCasesOwnsFiveDisjointCapabilityPorts(t *testing.T) {
	wantPorts := map[string]bool{
		"conversationExecutionStateDependencies":               true,
		"conversationExecutionModelDependencies":               true,
		"conversationExecutionToolDependencies":                true,
		"conversationExecutionSourceAuthorizationDependencies": true,
		"conversationExecutionLifecycleDependencies":           true,
	}
	useCases, err := parser.ParseFile(token.NewFileSet(), "conversation_use_cases.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	foundPorts := map[string]bool{}
	for _, declaration := range useCases.Decls {
		general, ok := declaration.(*ast.GenDecl)
		if !ok || general.Tok != token.TYPE {
			continue
		}
		for _, specification := range general.Specs {
			typeSpec, ok := specification.(*ast.TypeSpec)
			if !ok || typeSpec.Name.Name != "conversationExecutionUseCases" {
				continue
			}
			structure, ok := typeSpec.Type.(*ast.StructType)
			if !ok {
				t.Fatal("conversationExecutionUseCases must be a struct")
			}
			for _, field := range structure.Fields.List {
				identifier, embedded := field.Type.(*ast.Ident)
				if embedded && wantPorts[identifier.Name] {
					foundPorts[identifier.Name] = true
				}
				ast.Inspect(field.Type, func(node ast.Node) bool {
					identifier, ok := node.(*ast.Ident)
					if ok && (identifier.Name == "conversationExecutionUseCasesDependencies" || identifier.Name == "conversationUseCaseGraph" || strings.HasSuffix(identifier.Name, "UseCases")) {
						t.Errorf("Execution retains aggregate or peer dependency %s", identifier.Name)
					}
					return true
				})
			}
		}
	}
	for name := range wantPorts {
		if !foundPorts[name] {
			t.Errorf("Execution capability port %s is not held explicitly", name)
		}
	}

	dependencies, err := parser.ParseFile(token.NewFileSet(), "conversation_execution_dependencies.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	foundInterfaces := map[string]bool{}
	methodOwners := map[string]string{}
	for _, declaration := range dependencies.Decls {
		general, ok := declaration.(*ast.GenDecl)
		if !ok || general.Tok != token.TYPE {
			continue
		}
		for _, specification := range general.Specs {
			typeSpec, ok := specification.(*ast.TypeSpec)
			if !ok || !wantPorts[typeSpec.Name.Name] {
				continue
			}
			contract, ok := typeSpec.Type.(*ast.InterfaceType)
			if !ok {
				t.Errorf("Execution capability port %s is not an interface", typeSpec.Name.Name)
				continue
			}
			foundInterfaces[typeSpec.Name.Name] = true
			if len(contract.Methods.List) == 0 || len(contract.Methods.List) > 20 {
				t.Errorf("Execution capability port %s has %d members; keep each cohesive and bounded", typeSpec.Name.Name, len(contract.Methods.List))
			}
			for _, method := range contract.Methods.List {
				if len(method.Names) != 1 {
					t.Errorf("Execution capability port %s embeds another interface", typeSpec.Name.Name)
					continue
				}
				name := method.Names[0].Name
				if owner := methodOwners[name]; owner != "" {
					t.Errorf("Execution dependency %s belongs to both %s and %s", name, owner, typeSpec.Name.Name)
				}
				methodOwners[name] = typeSpec.Name.Name
				ast.Inspect(method.Type, func(node ast.Node) bool {
					identifier, ok := node.(*ast.Ident)
					if ok && (identifier.Name == "ConversationService" || identifier.Name == "conversationUseCaseGraph" || strings.HasSuffix(identifier.Name, "UseCases")) {
						t.Errorf("Execution capability %s exposes concrete composition type %s", name, identifier.Name)
					}
					return true
				})
			}
		}
	}
	for name := range wantPorts {
		if !foundInterfaces[name] {
			t.Errorf("missing Execution capability interface %s", name)
		}
	}
	if len(methodOwners) != 54 {
		t.Errorf("Execution external capability inventory=%d want=54; classify additions explicitly and remove obsolete dependencies", len(methodOwners))
	}

	state := &conversationUseCaseState{}
	execution := (&ConversationService{conversationUseCaseState: state}).bindConversationUseCases().conversationExecutionUseCases
	if execution.conversationExecutionStateDependencies == nil || execution.conversationExecutionModelDependencies == nil ||
		execution.conversationExecutionToolDependencies == nil || execution.conversationExecutionSourceAuthorizationDependencies == nil ||
		execution.conversationExecutionLifecycleDependencies == nil {
		t.Fatal("Conversation composition did not bind every Execution capability port")
	}
}

func TestConversationTaskUseCasesOwnsFiveDisjointCapabilityPorts(t *testing.T) {
	wantPorts := map[string]bool{
		"conversationTaskStateDependencies":         true,
		"conversationTaskContentDependencies":       true,
		"conversationTaskExecutionDependencies":     true,
		"conversationTaskAuthorizationDependencies": true,
		"conversationTaskLifecycleDependencies":     true,
	}
	assertConversationUseCaseCapabilityPorts(t, "conversationTaskUseCases", "conversationTaskUseCasesDependencies", "conversation_task_dependencies.go", wantPorts, 33)

	state := &conversationUseCaseState{}
	tasks := (&ConversationService{conversationUseCaseState: state}).bindConversationUseCases().conversationTaskUseCases
	if tasks.conversationTaskStateDependencies == nil || tasks.conversationTaskContentDependencies == nil ||
		tasks.conversationTaskExecutionDependencies == nil || tasks.conversationTaskAuthorizationDependencies == nil ||
		tasks.conversationTaskLifecycleDependencies == nil {
		t.Fatal("Conversation composition did not bind every Task capability port")
	}
}

func TestConversationToolUseCasesOwnsFiveDisjointCapabilityPorts(t *testing.T) {
	wantPorts := map[string]bool{
		"conversationToolStateDependencies":         true,
		"conversationToolModelDependencies":         true,
		"conversationToolExecutionDependencies":     true,
		"conversationToolAuthorizationDependencies": true,
		"conversationToolLifecycleDependencies":     true,
	}
	assertConversationUseCaseCapabilityPorts(t, "conversationToolUseCases", "conversationToolUseCasesDependencies", "conversation_tool_dependencies.go", wantPorts, 30)

	state := &conversationUseCaseState{}
	tools := (&ConversationService{conversationUseCaseState: state}).bindConversationUseCases().conversationToolUseCases
	if tools.conversationToolStateDependencies == nil || tools.conversationToolModelDependencies == nil ||
		tools.conversationToolExecutionDependencies == nil || tools.conversationToolAuthorizationDependencies == nil ||
		tools.conversationToolLifecycleDependencies == nil {
		t.Fatal("Conversation composition did not bind every Tool capability port")
	}
}

func TestConversationUseCaseStateDoesNotGrowAsDefaultDependencyBag(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "conversation_use_case_state.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	fields := 0
	found := false
	for _, declaration := range file.Decls {
		general, ok := declaration.(*ast.GenDecl)
		if !ok || general.Tok != token.TYPE {
			continue
		}
		for _, specification := range general.Specs {
			typeSpec, ok := specification.(*ast.TypeSpec)
			if !ok || typeSpec.Name.Name != "conversationUseCaseState" {
				continue
			}
			found = true
			structure, ok := typeSpec.Type.(*ast.StructType)
			if !ok {
				t.Fatal("conversationUseCaseState must be a struct")
			}
			for _, field := range structure.Fields.List {
				fields += max(1, len(field.Names))
				ast.Inspect(field.Type, func(node ast.Node) bool {
					identifier, ok := node.(*ast.Ident)
					if ok && (identifier.Name == "ConversationService" || identifier.Name == "conversationUseCaseGraph" || strings.HasSuffix(identifier.Name, "UseCases")) {
						t.Errorf("conversationUseCaseState retains composition object %s", identifier.Name)
					}
					return true
				})
			}
		}
	}
	if !found {
		t.Fatal("conversationUseCaseState was not found")
	}
	if fields > 44 {
		t.Errorf("conversationUseCaseState fields=%d exceed baseline=44; add a capability Port or cohesive component instead of growing shared state", fields)
	}
}

func assertConversationUseCaseCapabilityPorts(t *testing.T, useCaseName, forbiddenAggregate, dependencyFile string, wantPorts map[string]bool, wantMethods int) {
	t.Helper()
	useCases, err := parser.ParseFile(token.NewFileSet(), "conversation_use_cases.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	foundPorts := map[string]bool{}
	for _, declaration := range useCases.Decls {
		general, ok := declaration.(*ast.GenDecl)
		if !ok || general.Tok != token.TYPE {
			continue
		}
		for _, specification := range general.Specs {
			typeSpec, ok := specification.(*ast.TypeSpec)
			if !ok {
				continue
			}
			if typeSpec.Name.Name == forbiddenAggregate {
				t.Errorf("obsolete aggregate dependency %s was restored", forbiddenAggregate)
			}
			if typeSpec.Name.Name != useCaseName {
				continue
			}
			structure, ok := typeSpec.Type.(*ast.StructType)
			if !ok {
				t.Fatalf("%s must be a struct", useCaseName)
			}
			for _, field := range structure.Fields.List {
				identifier, embedded := field.Type.(*ast.Ident)
				if embedded && wantPorts[identifier.Name] {
					foundPorts[identifier.Name] = true
				}
				ast.Inspect(field.Type, func(node ast.Node) bool {
					identifier, ok := node.(*ast.Ident)
					if ok && (identifier.Name == forbiddenAggregate || identifier.Name == "conversationUseCaseGraph" || identifier.Name != useCaseName && strings.HasSuffix(identifier.Name, "UseCases")) {
						t.Errorf("%s retains aggregate or peer dependency %s", useCaseName, identifier.Name)
					}
					return true
				})
			}
		}
	}
	for name := range wantPorts {
		if !foundPorts[name] {
			t.Errorf("%s capability port %s is not held explicitly", useCaseName, name)
		}
	}

	dependencies, err := parser.ParseFile(token.NewFileSet(), dependencyFile, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	foundInterfaces := map[string]bool{}
	methodOwners := map[string]string{}
	for _, declaration := range dependencies.Decls {
		general, ok := declaration.(*ast.GenDecl)
		if !ok || general.Tok != token.TYPE {
			continue
		}
		for _, specification := range general.Specs {
			typeSpec, ok := specification.(*ast.TypeSpec)
			if !ok || !wantPorts[typeSpec.Name.Name] {
				continue
			}
			contract, ok := typeSpec.Type.(*ast.InterfaceType)
			if !ok {
				t.Errorf("%s capability port %s is not an interface", useCaseName, typeSpec.Name.Name)
				continue
			}
			foundInterfaces[typeSpec.Name.Name] = true
			if len(contract.Methods.List) == 0 || len(contract.Methods.List) > 20 {
				t.Errorf("%s capability port %s has %d members; keep each cohesive and bounded", useCaseName, typeSpec.Name.Name, len(contract.Methods.List))
			}
			for _, method := range contract.Methods.List {
				if len(method.Names) != 1 {
					t.Errorf("%s capability port %s embeds another interface", useCaseName, typeSpec.Name.Name)
					continue
				}
				name := method.Names[0].Name
				if owner := methodOwners[name]; owner != "" {
					t.Errorf("%s dependency %s belongs to both %s and %s", useCaseName, name, owner, typeSpec.Name.Name)
				}
				methodOwners[name] = typeSpec.Name.Name
				ast.Inspect(method.Type, func(node ast.Node) bool {
					identifier, ok := node.(*ast.Ident)
					if ok && (identifier.Name == "ConversationService" || identifier.Name == "conversationUseCaseGraph" || strings.HasSuffix(identifier.Name, "UseCases")) {
						t.Errorf("%s capability %s exposes concrete composition type %s", useCaseName, name, identifier.Name)
					}
					return true
				})
			}
		}
	}
	for name := range wantPorts {
		if !foundInterfaces[name] {
			t.Errorf("missing %s capability interface %s", useCaseName, name)
		}
	}
	if len(methodOwners) != wantMethods {
		t.Errorf("%s external capability inventory=%d want=%d; classify additions explicitly and remove obsolete dependencies", useCaseName, len(methodOwners), wantMethods)
	}
}

func TestConversationConstructionDoesNotInferDependenciesAtRuntime(t *testing.T) {
	for _, path := range []string{"conversation_service.go", "conversation_repository_ports.go"} {
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, declaration := range file.Decls {
			function, ok := declaration.(*ast.FuncDecl)
			if !ok || function.Body == nil {
				continue
			}
			if path == "conversation_service.go" && function.Name.Name != "NewConversationService" {
				continue
			}
			ast.Inspect(function.Body, func(node ast.Node) bool {
				if _, ok := node.(*ast.TypeAssertExpr); ok {
					t.Errorf("%s in %s discovers a dependency through a runtime type assertion", function.Name.Name, path)
				}
				return true
			})
		}
	}
}

func TestConversationGenerationUsesExecutionStepLoop(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "conversation_execution_agent_loop.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, declaration := range file.Decls {
		function, ok := declaration.(*ast.FuncDecl)
		if !ok || function.Name.Name != "Run" || function.Recv == nil {
			continue
		}
		ast.Inspect(function.Body, func(node ast.Node) bool {
			call, ok := node.(*ast.CallExpr)
			if !ok {
				return true
			}
			selector, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || selector.Sel.Name != "NewStepLoop" {
				return true
			}
			identifier, ok := selector.X.(*ast.Ident)
			if ok && identifier.Name == "execution" {
				found = true
			}
			return true
		})
	}
	if !found {
		t.Fatal("Conversation generation owns its iteration instead of delegating it to execution.StepLoop")
	}
	entry, err := parser.ParseFile(token.NewFileSet(), "conversation_execution.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, declaration := range entry.Decls {
		function, ok := declaration.(*ast.FuncDecl)
		if !ok || function.Name.Name != "generateConversationExecution" {
			continue
		}
		ast.Inspect(function.Body, func(node ast.Node) bool {
			if _, ownsStepCallback := node.(*ast.FuncLit); ownsStepCallback {
				t.Error("Conversation generation inlines a business-aware step callback instead of using conversationExecutionStepDriver")
			}
			return true
		})
	}
}

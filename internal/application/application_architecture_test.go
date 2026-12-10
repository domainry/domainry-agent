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

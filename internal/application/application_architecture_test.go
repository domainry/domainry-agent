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

package architecture

import (
	"go/ast"
	"go/token"
	"go/types"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/tools/go/packages"
)

// TestProductionErrorHandlingBoundaries is the CI error-audit gate. It uses
// type information so a void Close method or an intentionally ignored bool is
// not confused with an ignored error.
func TestProductionErrorHandlingBoundaries(t *testing.T) {
	t.Parallel()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := packages.Load(&packages.Config{
		Dir:  root,
		Mode: packages.NeedName | packages.NeedFiles | packages.NeedSyntax | packages.NeedTypes | packages.NeedTypesInfo,
	}, "./internal/...", "./cmd/...", "./module")
	if err != nil {
		t.Fatal(err)
	}
	if packages.PrintErrors(loaded) != 0 {
		t.Fatal("load production packages for error audit")
	}
	for _, current := range loaded {
		for index, file := range current.Syntax {
			path := current.GoFiles[index]
			loggingAliases := lowerLayerLoggingAliases(path, file)
			ast.Inspect(file, func(node ast.Node) bool {
				switch value := node.(type) {
				case *ast.AssignStmt:
					if assignmentDiscardsError(current.TypesInfo, value) {
						t.Errorf("%s: error return is discarded", current.Fset.Position(value.Pos()))
					}
				case *ast.DeferStmt:
					if cleanupMethod(value.Call.Fun) && expressionReturnsError(current.TypesInfo, value.Call) {
						t.Errorf("%s: deferred cleanup error is discarded; join it into the named return error", current.Fset.Position(value.Pos()))
					}
				case *ast.ExprStmt:
					if call, ok := value.X.(*ast.CallExpr); ok && expressionReturnsError(current.TypesInfo, call) && (cleanupMethod(call.Fun) || rowsIterationError(call.Fun)) {
						t.Errorf("%s: cleanup/iteration error is discarded", current.Fset.Position(value.Pos()))
					}
				case *ast.CallExpr:
					if isLowerLayerLogCall(value.Fun, loggingAliases) {
						t.Errorf("%s: lower layer logs an error; return it to the request, task, or worker responsibility boundary", current.Fset.Position(value.Pos()))
					}
					if isErrorStringClassifier(value) {
						t.Errorf("%s: error is classified by text; use errors.Is or errors.As", current.Fset.Position(value.Pos()))
					}
				case *ast.BinaryExpr:
					if isComparison(value.Op) && (containsErrorString(value.X) || containsErrorString(value.Y)) {
						t.Errorf("%s: error is compared by text; use errors.Is or errors.As", current.Fset.Position(value.Pos()))
					}
				}
				return true
			})
		}
	}
}

func lowerLayerLoggingAliases(path string, file *ast.File) map[string]bool {
	clean := filepath.ToSlash(path)
	lowerLayer := strings.Contains(clean, "/internal/adapters/") ||
		strings.Contains(clean, "/internal/enterprise/") ||
		strings.Contains(clean, "/internal/execution/") ||
		strings.Contains(clean, "/internal/harness/") ||
		strings.Contains(clean, "/internal/infrastructure/persistence/")
	if !lowerLayer {
		return nil
	}
	aliases := map[string]bool{}
	for _, spec := range file.Imports {
		pathValue, err := strconv.Unquote(spec.Path.Value)
		if err != nil || pathValue != "log" && pathValue != "log/slog" {
			continue
		}
		name := filepath.Base(pathValue)
		if spec.Name != nil {
			name = spec.Name.Name
		}
		aliases[name] = true
	}
	return aliases
}

func assignmentDiscardsError(info *types.Info, assignment *ast.AssignStmt) bool {
	if len(assignment.Rhs) == 1 {
		if tuple, ok := info.TypeOf(assignment.Rhs[0]).(*types.Tuple); ok && tuple.Len() == len(assignment.Lhs) {
			for index := 0; index < tuple.Len(); index++ {
				if blankIdentifier(assignment.Lhs[index]) && isErrorType(tuple.At(index).Type()) {
					return true
				}
			}
			return false
		}
	}
	if len(assignment.Rhs) != len(assignment.Lhs) {
		return false
	}
	for index, expression := range assignment.Rhs {
		if blankIdentifier(assignment.Lhs[index]) && expressionReturnsError(info, expression) {
			return true
		}
	}
	return false
}

func blankIdentifier(expression ast.Expr) bool {
	identifier, ok := expression.(*ast.Ident)
	return ok && identifier.Name == "_"
}

func expressionReturnsError(info *types.Info, expression ast.Expr) bool {
	typeValue := info.TypeOf(expression)
	if typeValue == nil {
		return false
	}
	if tuple, ok := typeValue.(*types.Tuple); ok {
		for index := 0; index < tuple.Len(); index++ {
			if isErrorType(tuple.At(index).Type()) {
				return true
			}
		}
		return false
	}
	return isErrorType(typeValue)
}

func isErrorType(typeValue types.Type) bool {
	errorInterface := types.Universe.Lookup("error").Type().Underlying().(*types.Interface)
	return types.Implements(typeValue, errorInterface)
}

func cleanupMethod(expression ast.Expr) bool {
	selector, ok := expression.(*ast.SelectorExpr)
	return ok && (selector.Sel.Name == "Close" || selector.Sel.Name == "Rollback")
}

func rowsIterationError(expression ast.Expr) bool {
	selector, ok := expression.(*ast.SelectorExpr)
	return ok && selector.Sel.Name == "Err"
}

func isLowerLayerLogCall(expression ast.Expr, aliases map[string]bool) bool {
	selector, ok := expression.(*ast.SelectorExpr)
	if !ok || !aliases[identifierName(selector.X)] {
		return false
	}
	switch selector.Sel.Name {
	case "Fatal", "Fatalf", "Fatalln", "Panic", "Panicf", "Panicln", "Print", "Printf", "Println", "Error", "ErrorContext", "Warn", "WarnContext":
		return true
	default:
		return false
	}
}

func isErrorStringClassifier(call *ast.CallExpr) bool {
	selector, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || identifierName(selector.X) != "strings" {
		return false
	}
	switch selector.Sel.Name {
	case "Contains", "EqualFold", "HasPrefix", "HasSuffix":
		for _, argument := range call.Args {
			if containsErrorString(argument) {
				return true
			}
		}
	}
	return false
}

func containsErrorString(expression ast.Expr) bool {
	found := false
	ast.Inspect(expression, func(node ast.Node) bool {
		call, ok := node.(*ast.CallExpr)
		if !ok {
			return true
		}
		selector, ok := call.Fun.(*ast.SelectorExpr)
		if ok && selector.Sel.Name == "Error" && len(call.Args) == 0 {
			found = true
			return false
		}
		return true
	})
	return found
}

func identifierName(expression ast.Expr) string {
	identifier, _ := expression.(*ast.Ident)
	if identifier == nil {
		return ""
	}
	return identifier.Name
}

func isComparison(operator token.Token) bool {
	return operator == token.EQL || operator == token.NEQ
}

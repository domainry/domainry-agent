package architecturemetrics

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"hash"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

const ReportVersion = 1

type Report struct {
	Version      int             `json:"version"`
	Module       string          `json:"module"`
	SourceSHA256 string          `json:"source_sha256"`
	Packages     []PackageMetric `json:"packages"`
}

type PackageMetric struct {
	Path            string              `json:"path"`
	Directory       string              `json:"directory"`
	ProductionFiles int                 `json:"production_files"`
	TestFiles       int                 `json:"test_files"`
	ProductionLines int                 `json:"production_lines"`
	TestLines       int                 `json:"test_lines"`
	DirectImports   []string            `json:"direct_imports"`
	FanOut          int                 `json:"fan_out"`
	LocalFanOut     []string            `json:"local_fan_out"`
	LocalFanIn      []string            `json:"local_fan_in"`
	Interfaces      []InterfaceMetric   `json:"interfaces,omitempty"`
	Structs         []StructMetric      `json:"structs,omitempty"`
	Constructors    []ConstructorMetric `json:"constructors,omitempty"`
}

type InterfaceMetric struct {
	Name                 string   `json:"name"`
	DirectMembers        int      `json:"direct_members"`
	ExpandedLocalMethods int      `json:"expanded_local_methods"`
	UnresolvedEmbeddings []string `json:"unresolved_embeddings,omitempty"`
}

type StructMetric struct {
	Name   string `json:"name"`
	Fields int    `json:"fields"`
}

type ConstructorMetric struct {
	Name         string `json:"name"`
	Dependencies int    `json:"dependencies"`
}

type packageSource struct {
	metric     PackageMetric
	interfaces map[string]*ast.InterfaceType
}

// Build derives a deterministic architecture report directly from Go source.
// Fan-out includes every distinct production import; local fan-in/out include
// only packages in the current module. Test files contribute to size metrics,
// but cannot change the production dependency graph or dependency surfaces.
func Build(root string) (Report, error) {
	root, err := filepath.Abs(strings.TrimSpace(root))
	if err != nil {
		return Report{}, fmt.Errorf("resolve architecture report root: %w", err)
	}
	module, err := readModulePath(filepath.Join(root, "go.mod"))
	if err != nil {
		return Report{}, err
	}
	packages := map[string]*packageSource{}
	digest := sha256.New()
	err = filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		relative, relErr := filepath.Rel(root, path)
		if relErr != nil {
			return relErr
		}
		if entry.IsDir() {
			if relative != "." && excludedDirectory(relative, entry.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(entry.Name(), ".go") {
			return nil
		}
		raw, readErr := os.ReadFile(path)
		if readErr != nil {
			return fmt.Errorf("read %s: %w", relative, readErr)
		}
		relative = filepath.ToSlash(relative)
		if digestErr := writeDigestFrame(digest, relative, raw); digestErr != nil {
			return digestErr
		}
		directory := filepath.ToSlash(filepath.Dir(relative))
		if directory == "." {
			directory = ""
		}
		packagePath := module
		if directory != "" {
			packagePath += "/" + directory
		}
		source := packages[packagePath]
		if source == nil {
			source = &packageSource{metric: PackageMetric{Path: packagePath, Directory: directory}, interfaces: map[string]*ast.InterfaceType{}}
			packages[packagePath] = source
		}
		lines := physicalLines(raw)
		if strings.HasSuffix(entry.Name(), "_test.go") {
			source.metric.TestFiles++
			source.metric.TestLines += lines
			return nil
		}
		source.metric.ProductionFiles++
		source.metric.ProductionLines += lines
		file, parseErr := parser.ParseFile(token.NewFileSet(), path, raw, 0)
		if parseErr != nil {
			return fmt.Errorf("parse %s: %w", relative, parseErr)
		}
		for _, imported := range file.Imports {
			value, unquoteErr := strconv.Unquote(imported.Path.Value)
			if unquoteErr != nil {
				return fmt.Errorf("decode import in %s: %w", relative, unquoteErr)
			}
			source.metric.DirectImports = append(source.metric.DirectImports, value)
		}
		collectDeclarations(file, source)
		return nil
	})
	if err != nil {
		return Report{}, fmt.Errorf("walk architecture report source: %w", err)
	}
	paths := make([]string, 0, len(packages))
	for path := range packages {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	localIncoming := map[string][]string{}
	for _, path := range paths {
		source := packages[path]
		source.metric.DirectImports = sortedUnique(source.metric.DirectImports)
		source.metric.FanOut = len(source.metric.DirectImports)
		for _, imported := range source.metric.DirectImports {
			if _, local := packages[imported]; !local {
				continue
			}
			source.metric.LocalFanOut = append(source.metric.LocalFanOut, imported)
			localIncoming[imported] = append(localIncoming[imported], path)
		}
		source.metric.LocalFanOut = sortedUnique(source.metric.LocalFanOut)
		finishTypeMetrics(source)
	}
	report := Report{Version: ReportVersion, Module: module, SourceSHA256: hex.EncodeToString(digest.Sum(nil)), Packages: make([]PackageMetric, 0, len(paths))}
	for _, path := range paths {
		source := packages[path]
		source.metric.LocalFanIn = sortedUnique(localIncoming[path])
		report.Packages = append(report.Packages, source.metric)
	}
	return report, nil
}

func writeDigestFrame(digest hash.Hash, relative string, raw []byte) error {
	for _, value := range [][]byte{[]byte(relative), {0}, raw, {0}} {
		if _, err := digest.Write(value); err != nil {
			return fmt.Errorf("hash architecture report source %s: %w", relative, err)
		}
	}
	return nil
}

func readModulePath(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read architecture report go.mod: %w", err)
	}
	for _, line := range strings.Split(string(raw), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[0] == "module" && strings.TrimSpace(fields[1]) != "" {
			return fields[1], nil
		}
	}
	return "", fmt.Errorf("architecture report module path is missing")
}

func excludedDirectory(relative, name string) bool {
	relative = filepath.ToSlash(relative)
	return strings.HasPrefix(name, ".") || name == "vendor" || relative == "docs/evidence" || strings.HasPrefix(relative, "docs/evidence/")
}

func physicalLines(raw []byte) int {
	if len(raw) == 0 {
		return 0
	}
	lines := bytes.Count(raw, []byte{'\n'})
	if raw[len(raw)-1] != '\n' {
		lines++
	}
	return lines
}

func collectDeclarations(file *ast.File, source *packageSource) {
	for _, declaration := range file.Decls {
		switch value := declaration.(type) {
		case *ast.GenDecl:
			if value.Tok != token.TYPE {
				continue
			}
			for _, specification := range value.Specs {
				typeSpec, ok := specification.(*ast.TypeSpec)
				if !ok {
					continue
				}
				switch declared := typeSpec.Type.(type) {
				case *ast.InterfaceType:
					source.interfaces[typeSpec.Name.Name] = declared
				case *ast.StructType:
					source.metric.Structs = append(source.metric.Structs, StructMetric{Name: typeSpec.Name.Name, Fields: fieldCount(declared.Fields)})
				}
			}
		case *ast.FuncDecl:
			if value.Recv == nil && value.Type.Results != nil && constructorName(value.Name.Name) {
				source.metric.Constructors = append(source.metric.Constructors, ConstructorMetric{Name: value.Name.Name, Dependencies: fieldCount(value.Type.Params)})
			}
		}
	}
}

func constructorName(name string) bool {
	if len(name) <= 3 {
		return false
	}
	return strings.HasPrefix(name, "New") || strings.HasPrefix(name, "new")
}

func fieldCount(fields *ast.FieldList) int {
	if fields == nil {
		return 0
	}
	count := 0
	for _, field := range fields.List {
		if len(field.Names) == 0 {
			count++
		} else {
			count += len(field.Names)
		}
	}
	return count
}

func finishTypeMetrics(source *packageSource) {
	interfaceNames := make([]string, 0, len(source.interfaces))
	for name := range source.interfaces {
		interfaceNames = append(interfaceNames, name)
	}
	sort.Strings(interfaceNames)
	for _, name := range interfaceNames {
		methods := map[string]bool{}
		unresolved := map[string]bool{}
		expandInterface(source.interfaces[name], source.interfaces, map[string]bool{name: true}, methods, unresolved)
		source.metric.Interfaces = append(source.metric.Interfaces, InterfaceMetric{
			Name: name, DirectMembers: len(source.interfaces[name].Methods.List), ExpandedLocalMethods: len(methods), UnresolvedEmbeddings: sortedKeys(unresolved),
		})
	}
	sort.Slice(source.metric.Structs, func(i, j int) bool { return source.metric.Structs[i].Name < source.metric.Structs[j].Name })
	sort.Slice(source.metric.Constructors, func(i, j int) bool { return source.metric.Constructors[i].Name < source.metric.Constructors[j].Name })
}

func expandInterface(subject *ast.InterfaceType, local map[string]*ast.InterfaceType, visiting map[string]bool, methods, unresolved map[string]bool) {
	for _, field := range subject.Methods.List {
		if len(field.Names) > 0 {
			for _, name := range field.Names {
				methods[name.Name] = true
			}
			continue
		}
		switch embedded := field.Type.(type) {
		case *ast.Ident:
			child := local[embedded.Name]
			if child == nil {
				unresolved[embedded.Name] = true
				continue
			}
			if !visiting[embedded.Name] {
				visiting[embedded.Name] = true
				expandInterface(child, local, visiting, methods, unresolved)
				delete(visiting, embedded.Name)
			}
		case *ast.InterfaceType:
			expandInterface(embedded, local, visiting, methods, unresolved)
		default:
			unresolved[formatExpression(embedded)] = true
		}
	}
}

func formatExpression(expression ast.Expr) string {
	switch value := expression.(type) {
	case *ast.SelectorExpr:
		if owner, ok := value.X.(*ast.Ident); ok {
			return owner.Name + "." + value.Sel.Name
		}
	case *ast.IndexExpr:
		return formatExpression(value.X)
	case *ast.IndexListExpr:
		return formatExpression(value.X)
	}
	return "external_or_constraint"
}

func sortedUnique(values []string) []string {
	if len(values) == 0 {
		return []string{}
	}
	seen := make(map[string]bool, len(values))
	for _, value := range values {
		seen[value] = true
	}
	return sortedKeys(seen)
}

func sortedKeys(values map[string]bool) []string {
	out := make([]string, 0, len(values))
	for value := range values {
		out = append(out, value)
	}
	sort.Strings(out)
	return out
}

package architecture

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestRootDirectoryContainsOnlyModuleEntrypoints(t *testing.T) {
	entries, err := os.ReadDir("../..")
	if err != nil {
		t.Fatal(err)
	}
	allowed := map[string]bool{
		"cmd": true, "docs": true, "internal": true,
		"module": true,
	}
	for _, entry := range entries {
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		if !allowed[entry.Name()] {
			t.Errorf("root directory %q is not a public module entrypoint", entry.Name())
		}
	}
}

func TestInternalProductionPackagesAreNotEmptyForwardingShells(t *testing.T) {
	entries := map[string][]string{}
	err := filepath.WalkDir("..", func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		name := entry.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			return nil
		}
		directory := filepath.Dir(path)
		entries[directory] = append(entries[directory], path)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	fileSet := token.NewFileSet()
	for directory, paths := range entries {
		substantive := false
		for _, path := range paths {
			file, parseErr := parser.ParseFile(fileSet, path, nil, 0)
			if parseErr != nil {
				t.Errorf("parse %s: %v", path, parseErr)
				continue
			}
			for _, declaration := range file.Decls {
				switch value := declaration.(type) {
				case *ast.FuncDecl:
					substantive = true
				case *ast.GenDecl:
					if value.Tok == token.VAR {
						substantive = true
					}
					if value.Tok == token.TYPE {
						for _, spec := range value.Specs {
							typeSpec, ok := spec.(*ast.TypeSpec)
							if ok && !typeSpec.Assign.IsValid() {
								substantive = true
							}
						}
					}
				}
			}
		}
		if !substantive {
			t.Errorf("%s is an empty or alias-only production package", directory)
		}
	}
}

func TestAssemblyContainsOnlyDeploymentModes(t *testing.T) {
	entries, err := os.ReadDir("../assembly")
	if err != nil {
		t.Fatal(err)
	}
	allowed := map[string]bool{"module": true, "saas": true}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		if !entry.IsDir() || !allowed[entry.Name()] {
			t.Errorf("internal/assembly contains non-deployment entry %q", entry.Name())
		}
	}
}

// Applications own policy and orchestration. Concrete storage, transports and
// other service implementations belong behind SDK contracts and composition.
func TestApplicationDoesNotImportAdaptersOrOtherServiceImplementations(t *testing.T) {
	const own = "github.com/domainry/domainry-agent/"
	err := filepath.WalkDir("../application", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		for _, spec := range file.Imports {
			importPath, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				return err
			}
			if !strings.HasPrefix(importPath, "github.com/domainry/") {
				continue
			}
			if strings.HasPrefix(importPath, own) {
				local := strings.TrimPrefix(importPath, own)
				for _, adapter := range []string{"internal/infrastructure", "internal/transport", "internal/assembly", "module", "remote", "server", "web"} {
					if local == adapter || strings.HasPrefix(local, adapter+"/") {
						t.Errorf("%s imports concrete adapter %s", path, importPath)
					}
				}
				continue
			}
			module := strings.Split(strings.TrimPrefix(importPath, "github.com/domainry/"), "/")[0]
			if !strings.HasSuffix(module, "-sdk") && module != "domainry-foundation" && !strings.HasSuffix(importPath, "/contract") {
				t.Errorf("%s imports another service implementation %s; depend on its public contract", path, importPath)
			}
			if strings.Contains(importPath, "/internal/") {
				t.Errorf("%s bypasses another module's public boundary: %s", path, importPath)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestOnlyModelAdapterFactoryConstructsConcreteConversationModels(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	allowed := map[string]bool{
		filepath.Join(root, "internal", "adapters", "model", "conversation_model.go"): true,
		filepath.Join(root, "internal", "adapters", "model", "registry.go"):           true,
		filepath.Join(root, "module", "module.go"):                                    true,
	}
	err = filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			name := entry.Name()
			if name == ".git" || name == "docs" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") || allowed[path] {
			return nil
		}
		raw, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		if strings.Contains(string(raw), "NewConversationModel(") {
			t.Errorf("%s bypasses the compiled Model Adapter Factory registry", path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// Core Agent code may depend on another module's SDK or a public, reusable
// library package, but selecting another module's runnable implementation is a
// composition-root responsibility. This keeps module mode injectable and SaaS
// mode free to bind the same SDK contract to a remote client.
func TestCoreDoesNotImportForeignModuleImplementations(t *testing.T) {
	roots := []string{"../../module", "../application", "../composition", "../dataaccess", "../execution", "../infrastructure"}
	for _, root := range roots {
		if _, err := os.Stat(root); os.IsNotExist(err) {
			continue
		} else if err != nil {
			t.Fatal(err)
		}
		err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ImportsOnly)
			if err != nil {
				return err
			}
			for _, spec := range file.Imports {
				importPath, err := strconv.Unquote(spec.Path.Value)
				if err != nil {
					return err
				}
				const domainry = "github.com/domainry/"
				if !strings.HasPrefix(importPath, domainry) {
					continue
				}
				parts := strings.Split(strings.TrimPrefix(importPath, domainry), "/")
				repository := parts[0]
				if repository == "domainry-agent" || repository == "domainry-foundation" || strings.HasSuffix(repository, "-sdk") || len(parts) < 2 {
					if len(parts) < 2 && repository != "domainry-agent" && repository != "domainry-foundation" && !strings.HasSuffix(repository, "-sdk") {
						t.Errorf("%s selects foreign implementation root %s; inject its SDK boundary from a composition root", path, importPath)
					}
					continue
				}
				switch parts[1] {
				case "internal", "module", "remote", "server", "web", "webhost":
					t.Errorf("%s selects foreign implementation %s; inject its SDK boundary from a composition root", path, importPath)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestPersistenceImplementationStaysInternal(t *testing.T) {
	for _, path := range []string{"../../persistence", "../../infrastructure"} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("Agent implementation exposes public persistence package %s", path)
		}
	}
}

func TestModuleUsesTaggedDependencies(t *testing.T) {
	content, err := os.ReadFile("../../go.mod")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(content), "replace ") || strings.Contains(string(content), "../domainry-") {
		t.Fatal("Agent must consume released module tags, not local directory replacements")
	}
}

// Account business protocols belong in Connector SDK / Tools adapters. The
// execution and artifact orchestration must stay generic as families are added.
func TestExecutionDoesNotDependOnAccountBusinessProtocols(t *testing.T) {
	for _, root := range []string{"../application", "../execution", "../composition/conversation"} {
		err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ImportsOnly)
			if err != nil {
				return err
			}
			for _, spec := range file.Imports {
				imported, err := strconv.Unquote(spec.Path.Value)
				if err != nil {
					return err
				}
				if strings.HasPrefix(imported, "github.com/domainry/domainry-connector-sdk/") || strings.HasPrefix(imported, "github.com/domainry/domainry-connectors/") || strings.HasPrefix(imported, "github.com/domainry/domainry-tools/internal/") {
					t.Errorf("%s depends on account business adapter/protocol %s", path, imported)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestLifecycleOwnershipDoesNotCrossDomainTables(t *testing.T) {
	subject, err := os.ReadFile(filepath.Join("..", "infrastructure", "persistence", "database", "agent", "subject_lifecycle.go"))
	if err != nil {
		t.Fatal(err)
	}
	for _, foreign := range []string{"_agent_attachments"} {
		if strings.Contains(string(subject), foreign) {
			t.Errorf("Agent subject lifecycle reaches another owner's table %q", foreign)
		}
	}
	conversation, err := os.ReadFile(filepath.Join("..", "infrastructure", "persistence", "database", "agent", "conversation_store.go"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(conversation)
	start := strings.Index(text, "func (s *ConversationStore) DeleteForRequest")
	if start < 0 {
		t.Fatal("conversation deletion implementation was not found")
	}
	end := strings.Index(text[start:], "func (s *ConversationStore) Messages")
	if end < 0 {
		t.Fatal("conversation deletion implementation end was not found")
	}
	if !strings.Contains(text[start:start+end], "deleteConversationAttachments") {
		t.Fatal("Agent conversation deletion did not queue its owned attachment cleanup")
	}
}

func TestExecutionCapacityStaysInsideAgentSDKAndPersistenceBoundary(t *testing.T) {
	application, err := os.ReadFile(filepath.Join("..", "application", "conversation_repository_ports.go"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(application), "persistence.ConversationCapacityRepository") || strings.Contains(string(application), "domainry-runtime") {
		t.Fatal("conversation capacity must use the SDK persistence port without a Runtime dependency")
	}
	store, err := os.ReadFile(filepath.Join("..", "infrastructure", "persistence", "database", "agent", "conversation_capacity_store.go"))
	if err != nil {
		t.Fatal(err)
	}
	for _, foreign := range []string{"domainry-runtime", "domainry-identity", "_runtime_", "_identity_"} {
		if strings.Contains(string(store), foreign) {
			t.Fatalf("Agent capacity persistence crossed owner boundary %q", foreign)
		}
	}
}

func TestPolicyAndObserverRemainSeparateTypedBoundaries(t *testing.T) {
	lifecycleRaw, err := os.ReadFile(filepath.Join("..", "application", "conversation_lifecycle.go"))
	if err != nil {
		t.Fatal(err)
	}
	lifecycle := string(lifecycleRaw)
	for _, forbidden := range []string{
		"func (s *ConversationService) dispatchConversationLifecycle(",
		"Trusted lifecycle planning guidance",
		"lifecycleExtensions",
	} {
		if strings.Contains(lifecycle, forbidden) {
			t.Fatalf("Conversation Lifecycle restored the mixed Policy/Observer boundary %q", forbidden)
		}
	}
	for _, required := range []string{
		"ConversationLifecyclePolicyRegistration",
		"ConversationLifecycleObserverRegistration",
		"evaluateConversationLifecyclePolicies",
		"observeConversationLifecycle",
		"conversationLifecycleDiagnosticQueue",
	} {
		if !strings.Contains(lifecycle, required) {
			t.Fatalf("Conversation Lifecycle lost typed boundary %q", required)
		}
	}

	portsRaw, err := os.ReadFile(filepath.Join("..", "harness", "ports", "effect_extension.go"))
	if err != nil {
		t.Fatal(err)
	}
	ports := string(portsRaw)
	if !strings.Contains(ports, "type EffectAdmissionPolicy interface") || !strings.Contains(ports, "type EffectObserver interface") || strings.Contains(ports, "EffectResult") {
		t.Fatal("Effect Policy/Observer ports can mutate or share Handler result contracts")
	}

	runtimeRaw, err := os.ReadFile(filepath.Join("..", "execution", "effect_runtime.go"))
	if err != nil {
		t.Fatal(err)
	}
	runtime := string(runtimeRaw)
	settle := strings.Index(runtime, "session.SettleEffects")
	observe := strings.Index(runtime, "runtime.extensions.ObserveCommitted")
	if settle < 0 || observe < settle {
		t.Fatal("Effect Observer is not restricted to committed settlement facts")
	}
}

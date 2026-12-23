// embed-prompts validates source assets and generates runtime Go constants.
package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"
)

type toolPrompt struct {
	Description string     `yaml:"description"`
	Notes       *roleNotes `yaml:"notes,omitempty"`
}

type roleNotes struct {
	Main  string `yaml:"role_main"`
	Child string `yaml:"role_child"`
}

var assetName = regexp.MustCompile(`^[a-z][a-z0-9]*(?:-[a-z0-9]+)*$`)
var toolName = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)
var messageName = regexp.MustCompile(`^[A-Z][A-Za-z0-9]*$`)

// Role prompts have one canonical source, system.yaml.
var rolePromptNames = map[string]bool{
	"System": true, "Coding": true, "Main": true, "Child": true, "Btw": true,
}

// Reserved names belong to the handwritten prompts API.
var reservedNames = map[string]bool{
	"ToolDescription": true, "ChildToolDescription": true, "ToolNames": true,
}

func main() {
	root := flag.String("root", ".", "repository root containing prompt/ and internal/")
	output := flag.String("output", "internal/prompts/assets_generated.go", "output path relative to root")
	flag.Parse()
	if err := generate(*root, *output); err != nil {
		fmt.Fprintln(os.Stderr, "embed-prompts:", err)
		os.Exit(1)
	}
}

func decodeYAML(path string, out any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	d := yaml.NewDecoder(bytes.NewReader(data))
	d.KnownFields(true)
	if err = d.Decode(out); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	var extra any
	if err = d.Decode(&extra); err != io.EOF {
		return fmt.Errorf("%s: expected exactly one YAML document", path)
	}
	return nil
}

func validText(text string) bool {
	return strings.TrimSpace(text) != "" && utf8.ValidString(text) && !strings.ContainsRune(text, 0)
}

func registeredTools(root string) (map[string]bool, error) {
	names := map[string]bool{}
	for _, dir := range []string{"internal/tool", "internal/session"} {
		files, err := os.ReadDir(filepath.Join(root, dir))
		if err != nil {
			return nil, err
		}
		for _, entry := range files {
			if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") || strings.HasSuffix(entry.Name(), "_test.go") {
				continue
			}
			path := filepath.Join(root, dir, entry.Name())
			file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
			if err != nil {
				return nil, err
			}
			ast.Inspect(file, func(node ast.Node) bool {
				call, ok := node.(*ast.CallExpr)
				if !ok || len(call.Args) < 3 {
					return true
				}
				registered := false
				switch fn := call.Fun.(type) {
				case *ast.Ident:
					registered = dir == "internal/tool" && fn.Name == "Register"
				case *ast.SelectorExpr:
					pkg, ok := fn.X.(*ast.Ident)
					registered = ok && pkg.Name == "tool" && fn.Sel.Name == "Register"
				}
				if registered {
					literal, ok := call.Args[1].(*ast.BasicLit)
					if ok && literal.Kind == token.STRING {
						name, err := strconv.Unquote(literal.Value)
						if err == nil {
							names[name] = true
						}
					}
				}
				return true
			})
		}
	}
	return names, nil
}

func generate(root, output string) error {
	directory := filepath.Join(root, "prompt")
	entries, err := os.ReadDir(directory)
	if err != nil {
		return err
	}
	texts := map[string]string{}
	messageAssets := []string{"system.yaml", "runtime.yaml", "tool-messages.yaml"}
	for _, entry := range entries {
		name := entry.Name()
		// Bundled skills are embedded by their own package from this canonical
		// subtree, rather than flattened into generated instruction constants.
		if name == "skills" && entry.IsDir() {
			continue
		}
		if name == "README.md" {
			continue
		}
		if name == "tools.yaml" || name == "system.yaml" || name == "runtime.yaml" || name == "tool-messages.yaml" {
			continue
		}
		if !entry.IsDir() && strings.HasSuffix(name, "-messages.yaml") && assetName.MatchString(strings.TrimSuffix(name, ".yaml")) {
			messageAssets = append(messageAssets, name)
			continue
		}
		stem := strings.TrimSuffix(name, ".md")
		if entry.IsDir() || !strings.HasSuffix(name, ".md") || !assetName.MatchString(stem) {
			return fmt.Errorf("unsupported prompt asset %s", name)
		}
		data, err := os.ReadFile(filepath.Join(directory, name))
		if err != nil {
			return err
		}
		if !validText(string(data)) {
			return fmt.Errorf("%s must contain nonempty UTF-8 text without NUL", name)
		}
		var symbol strings.Builder
		for _, word := range strings.Split(stem, "-") {
			symbol.WriteString(strings.ToUpper(word[:1]) + word[1:])
		}
		key := symbol.String()
		if rolePromptNames[key] {
			return fmt.Errorf("prompt %s must be defined in system.yaml, not %s", key, name)
		}
		if _, found := texts[key]; found || reservedNames[key] {
			return fmt.Errorf("duplicate or reserved prompt name %s", name)
		}
		texts[key] = string(data)
	}
	// Role instructions, runtime guidance and tool-result messages become
	// constants, so Go's printf vet checks validate templates at their callers.
	for _, name := range messageAssets {
		var messages map[string]yaml.Node
		if err := decodeYAML(filepath.Join(directory, name), &messages); err != nil {
			return err
		}
		if len(messages) == 0 {
			return fmt.Errorf("%s must contain model-facing messages", name)
		}
		for key, node := range messages {
			if name == "system.yaml" && !rolePromptNames[key] {
				return fmt.Errorf("system.yaml has unknown role prompt %s", key)
			}
			if name != "system.yaml" && rolePromptNames[key] {
				return fmt.Errorf("prompt %s must be defined in system.yaml, not %s", key, name)
			}
			if !messageName.MatchString(key) || reservedNames[key] {
				return fmt.Errorf("%s has invalid or reserved message name %s", name, key)
			}
			if _, found := texts[key]; found {
				return fmt.Errorf("duplicate prompt name %s in %s", key, name)
			}
			if node.Kind != yaml.ScalarNode || node.Tag != "!!str" || !validText(node.Value) {
				return fmt.Errorf("%s message %s must contain nonempty UTF-8 text without NUL", name, key)
			}
			texts[key] = node.Value
		}
		if name == "system.yaml" {
			for key := range rolePromptNames {
				if _, found := messages[key]; !found {
					return fmt.Errorf("missing required prompt %s in system.yaml", key)
				}
			}
		}
	}
	for name, slots := range map[string]int{"Compaction": 0, "CompactionFocus": 1} {
		text, found := texts[name]
		if !found {
			return fmt.Errorf("missing required prompt %s", name)
		}
		if strings.Count(text, "%s") != slots || strings.Contains(strings.ReplaceAll(text, "%s", ""), "%") {
			return fmt.Errorf("%s format must contain exactly %d %%s placeholders", name, slots)
		}
	}
	var generated bytes.Buffer
	generated.WriteString("// Code generated by cmd/embed-prompts; DO NOT EDIT.\n\npackage prompts\n\n")
	keys := make([]string, 0, len(texts))
	for key := range texts {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		fmt.Fprintf(&generated, "// %s is generated from the canonical prompt asset.\nconst %s = %q\n\n", key, key, texts[key])
	}
	if err := generateTools(root, &generated); err != nil {
		return err
	}
	return writeGenerated(filepath.Join(root, output), generated.Bytes())
}

func generateTools(root string, generated *bytes.Buffer) error {
	var tools map[string]toolPrompt
	if err := decodeYAML(filepath.Join(root, "prompt", "tools.yaml"), &tools); err != nil {
		return err
	}
	expected, err := registeredTools(root)
	if err != nil {
		return err
	}
	for name := range expected {
		if _, ok := tools[name]; !ok {
			return fmt.Errorf("missing prompt for registered tool %s", name)
		}
	}
	for name, tool := range tools {
		if !toolName.MatchString(name) || !expected[name] {
			return fmt.Errorf("prompt names unregistered tool %s", name)
		}
		if !validText(tool.Description) {
			return fmt.Errorf("tool %s has empty/invalid description", name)
		}
	}
	generated.WriteString("var toolPrompts = map[string]toolPrompt{\n")
	keys := make([]string, 0, len(tools))
	for key := range tools {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		tool := tools[key]
		mainText, childText, err := tool.descriptions()
		if err != nil {
			return fmt.Errorf("tool %s: %w", key, err)
		}
		fmt.Fprintf(generated, "%q: {Description: %q, ChildDescription: %q},\n", key, mainText, childText)
	}
	generated.WriteString("}\n")
	return nil
}

// Resolve role slots at build time. Shared descriptions need no child override.
func (tool toolPrompt) descriptions() (mainText, childText string, err error) {
	const slot = "{{role}}"
	mainText = tool.Description
	if strings.Contains(mainText, slot) {
		if tool.Notes == nil || !validText(tool.Notes.Main) || !validText(tool.Notes.Child) {
			return "", "", errors.New("requires role_main and role_child notes")
		}
		childText = strings.ReplaceAll(mainText, slot, tool.Notes.Child)
		mainText = strings.ReplaceAll(mainText, slot, tool.Notes.Main)
	} else if tool.Notes != nil {
		return "", "", errors.New("unused role notes")
	}
	if strings.Contains(mainText, "{{") || strings.Contains(childText, "{{") {
		return "", "", errors.New("unresolved placeholder")
	}
	return mainText, childText, nil
}

func writeGenerated(target string, generated []byte) error {
	source, err := format.Source(generated)
	if err != nil {
		return fmt.Errorf("format generated prompts: %w", err)
	}
	prior, err := os.ReadFile(target)
	if err == nil && bytes.Equal(prior, source) {
		return nil
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err = os.MkdirAll(filepath.Dir(target), 0755); err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(target), ".prompts-*.go")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	if _, err = file.Write(source); err != nil {
		file.Close()
		return err
	}
	if err = file.Chmod(0644); err != nil {
		file.Close()
		return err
	}
	if err = file.Close(); err != nil {
		return err
	}
	return os.Rename(file.Name(), target)
}

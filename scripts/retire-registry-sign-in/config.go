package main

import (
	"bytes"
	"errors"
	"io"
	"reflect"

	"github.com/siderolabs/talos/pkg/machinery/config/configloader"
	"gopkg.in/yaml.v3"
)

const (
	registryHost     = "ghcr.io"
	registryDocument = "RegistryAuthConfig"
)

// signInPath leads to the retired sign-in inside the v1alpha1 document.
var signInPath = []string{"machine", "registries", "config", registryHost, "auth"}

// These errors are fixed texts. The library's own errors can quote the
// configuration, so they are never wrapped or printed.
var (
	errConfig = errors.New("the machine configuration could not be read")
	errScope  = errors.New("the sign-in cannot be removed without changing something else")
)

// findings says which forms of a sign-in a configuration holds.
type findings struct{ oldBlock, document bool }

func inspect(raw []byte) (findings, error) {
	provider, err := configloader.NewFromBytes(raw)
	if err != nil {
		return findings{}, errConfig
	}
	v1 := provider.RawV1Alpha1()
	if v1 == nil || v1.MachineConfig == nil {
		return findings{}, errConfig
	}
	var found findings
	//nolint:staticcheck // The deprecated block is what this program retires.
	if entry := v1.MachineConfig.MachineRegistries.RegistryConfig[registryHost]; entry != nil {
		found.oldBlock = entry.RegistryAuth != nil
	}
	for _, document := range provider.Documents() {
		if document.Kind() == registryDocument {
			found.document = true
		}
	}
	return found, nil
}

// withoutSignIn cuts the lines of the retired sign-in out of raw. Every other
// byte stays as it is. A parent that held only the sign-in goes with it, so no
// empty block remains. It returns the dotted path of what was cut.
//
// The cut is proven on the parsed result: the new text must equal the old one
// with exactly that path deleted. Any other shape is refused.
func withoutSignIn(raw []byte) ([]byte, string, error) {
	before, err := inspect(raw)
	if err != nil {
		return nil, "", err
	}
	if !before.oldBlock {
		return nil, "", errScope
	}
	nodes, trees, err := parse(raw)
	if err != nil {
		return nil, "", err
	}
	target := -1
	for i, node := range nodes {
		if _, _, found := lookup(node, signInPath[0]); found {
			if _, _, separate := lookup(node, "kind"); !separate {
				if target != -1 {
					return nil, "", errScope
				}
				target = i
			}
		}
	}
	if target == -1 {
		return nil, "", errScope
	}

	// Walk to the sign-in. The cut starts at the highest key below "machine"
	// from which every step holds a single entry.
	var cut *yaml.Node
	depth, node := 0, nodes[target]
	for i, name := range signInPath {
		if node.Kind != yaml.MappingNode || node.Style&yaml.FlowStyle != 0 {
			return nil, "", errScope
		}
		key, value, found := lookup(node, name)
		if !found {
			return nil, "", errScope
		}
		if i == 1 || i > 1 && len(node.Content) != 2 {
			cut, depth = key, i+1
		}
		node = value
	}
	first, last := cut.Line, lastLine(node)
	lines := bytes.SplitAfter(raw, []byte("\n"))
	if first < 1 || last < first || last > len(lines) || !oneLineEach(node, lines) {
		return nil, "", errScope
	}
	out := bytes.Join(append(append([][]byte{}, lines[:first-1]...), lines[last:]...), nil)

	parent := trees[target]
	for _, name := range signInPath[:depth-1] {
		next, ok := parent[name].(map[string]any)
		if !ok {
			return nil, "", errScope
		}
		parent = next
	}
	delete(parent, signInPath[depth-1])
	_, result, err := parse(out)
	if err != nil || !reflect.DeepEqual(result, trees) {
		return nil, "", errScope
	}
	after, err := inspect(out)
	if err != nil || after.oldBlock || after.document != before.document {
		return nil, "", errScope
	}
	path := signInPath[0]
	for _, name := range signInPath[1:depth] {
		path += "." + name
	}
	return out, path, nil
}

// sameSettings compares the parsed documents, because Talos may write them
// back in another layout.
func sameSettings(a, b []byte) bool {
	_, left, leftErr := parse(a)
	_, right, rightErr := parse(b)
	return leftErr == nil && rightErr == nil && len(left) > 0 && reflect.DeepEqual(left, right)
}

func parse(raw []byte) ([]*yaml.Node, []map[string]any, error) {
	var nodes []*yaml.Node
	var trees []map[string]any
	decoder := yaml.NewDecoder(bytes.NewReader(raw))
	for {
		var document yaml.Node
		err := decoder.Decode(&document)
		if errors.Is(err, io.EOF) {
			return nodes, trees, nil
		}
		if err != nil || len(document.Content) != 1 || document.Content[0].Kind != yaml.MappingNode {
			return nil, nil, errConfig
		}
		tree := map[string]any{}
		if document.Decode(&tree) != nil {
			return nil, nil, errConfig
		}
		nodes, trees = append(nodes, document.Content[0]), append(trees, tree)
	}
}

func lookup(mapping *yaml.Node, name string) (key, value *yaml.Node, found bool) {
	if mapping.Kind != yaml.MappingNode {
		return nil, nil, false
	}
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value == name {
			return mapping.Content[i], mapping.Content[i+1], true
		}
	}
	return nil, nil, false
}

// oneLineEach requires every field of the sign-in to be complete on its own
// line. A value that continues could otherwise leave a part behind that reads as
// a comment, which the comparison of the parsed results cannot see.
func oneLineEach(signIn *yaml.Node, lines [][]byte) bool {
	if signIn.Kind != yaml.MappingNode {
		return false
	}
	for i := 0; i+1 < len(signIn.Content); i += 2 {
		key, value := signIn.Content[i], signIn.Content[i+1]
		var alone map[string]yaml.Node
		if value.Kind != yaml.ScalarNode || value.Line != key.Line || value.Line > len(lines) ||
			value.Style&(yaml.LiteralStyle|yaml.FoldedStyle) != 0 ||
			yaml.Unmarshal(lines[value.Line-1], &alone) != nil || alone[key.Value].Value != value.Value {
			return false
		}
	}
	return true
}

func lastLine(node *yaml.Node) int {
	last := node.Line
	for _, child := range node.Content {
		last = max(last, lastLine(child))
	}
	return last
}

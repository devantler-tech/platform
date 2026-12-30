// Report the pinned KSail release shared by validation, delivery, and Stage recovery.
package main

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"regexp"

	"gopkg.in/yaml.v3"
)

const (
	ciWorkflow                 = ".github/workflows/ci.yaml"
	storagePoolPreviewWorkflow = ".github/workflows/observe-talos-storage-pool-layout.yaml"
	workloadValidationPin      = "KSAIL_WORKLOAD_VALIDATION_VERSION"
)

var releaseVersion = regexp.MustCompile("^((0|[1-9][0-9]*)[.]){2}(0|[1-9][0-9]*)$")

func main() {
	version, err := deploymentVersion()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Println(version)
}

func deploymentVersion() (string, error) {
	var pins [][]byte
	for _, path := range []string{
		ciWorkflow, ".github/workflows/cd.yaml", ".github/actions/deploy-prod/action.yml",
		".github/workflows/validate-main.yaml", ".github/workflows/dr-rebuild.yaml",
		".github/workflows/resize-permanent-servers.yaml",
		".github/workflows/rehearse-stage-infrastructure.yaml",
		".github/workflows/rehearse-stage-rebuild.yaml",
	} {
		data, err := os.ReadFile(path)
		if err != nil {
			return "", fmt.Errorf("read deployment pin %s: %w", path, err)
		}
		if path == ciWorkflow {
			if _, err := verifyVersionPins(workloadValidationPin, data); err != nil {
				return "", fmt.Errorf("invalid workload validation pin: %w", err)
			}
		}
		pins = append(pins, data)
	}
	version, err := verifyPins(pins...)
	if err != nil {
		return "", err
	}
	preview, err := os.ReadFile(storagePoolPreviewWorkflow)
	if err != nil {
		return "", fmt.Errorf("read storage pool preview pin: %w", err)
	}
	if _, err := verifyPins(preview); err != nil {
		return "", fmt.Errorf("invalid storage pool preview pin: %w", err)
	}
	return version, nil
}
func documents(data []byte) ([]*yaml.Node, error) {
	d := yaml.NewDecoder(bytes.NewReader(data))
	var docs []*yaml.Node
	for {
		var node yaml.Node
		if err := d.Decode(&node); err == io.EOF {
			break
		} else if err != nil {
			return nil, err
		}
		if len(node.Content) != 1 || node.Content[0].Kind != yaml.MappingNode {
			return nil, fmt.Errorf("expected mapping documents")
		}
		if err := unambiguous(&node); err != nil {
			return nil, err
		}
		docs = append(docs, &node)
	}
	if len(docs) == 0 {
		return nil, fmt.Errorf("empty YAML input")
	}
	return docs, nil
}

func unambiguous(n *yaml.Node) error {
	if n.Kind == yaml.AliasNode {
		return fmt.Errorf("aliases are unsupported in the render evidence")
	}
	if n.Kind == yaml.MappingNode {
		seen := map[string]bool{}
		for i := 0; i < len(n.Content); i += 2 {
			key := n.Content[i]
			if key.Kind != yaml.ScalarNode || key.Tag != "!!str" || seen[key.Value] {
				return fmt.Errorf("ambiguous YAML key %q", key.Value)
			}
			seen[key.Value] = true
		}
	}
	for _, child := range n.Content {
		if err := unambiguous(child); err != nil {
			return err
		}
	}
	return nil
}

func verifyPins(inputs ...[]byte) (string, error) {
	return verifyVersionPins("KSAIL_VERSION", inputs...)
}

func verifyVersionPins(key string, inputs ...[]byte) (string, error) {
	if len(inputs) == 0 {
		return "", fmt.Errorf("deployment pin evidence absent")
	}
	selectedVersion := ""
	for _, data := range inputs {
		docs, err := documents(data)
		if err != nil || len(docs) != 1 {
			return "", fmt.Errorf("invalid deployment pin document: %v", err)
		}
		count := 0
		var visit func(*yaml.Node) error
		visit = func(n *yaml.Node) error {
			if n.Kind == yaml.MappingNode {
				for i := 0; i < len(n.Content); i += 2 {
					if n.Content[i].Value != key {
						continue
					}
					v := n.Content[i+1]
					if v.Kind != yaml.ScalarNode || v.Tag != "!!str" || !releaseVersion.MatchString(v.Value) {
						return fmt.Errorf("KSail deployment pin %q is not an explicit release version", v.Value)
					}
					if selectedVersion != "" && v.Value != selectedVersion {
						return fmt.Errorf("divergent KSail deployment pins %q and %q", selectedVersion, v.Value)
					}
					selectedVersion = v.Value
					count++
				}
			}
			for _, child := range n.Content {
				if err := visit(child); err != nil {
					return err
				}
			}
			return nil
		}
		if err := visit(docs[0]); err != nil {
			return "", err
		}
		if count == 0 {
			return "", fmt.Errorf("missing explicit %s pin", key)
		}
	}
	return selectedVersion, nil
}

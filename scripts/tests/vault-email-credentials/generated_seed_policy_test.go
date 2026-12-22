package emailcredentials_test

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const seedReplaceReason = "platform.devantler.tech/generated-push-replace-reason"

type generatedSeedManifest struct {
	Kind     string
	Metadata struct {
		Name, Namespace string
		Annotations     map[string]string
	}
	Spec struct {
		Target       struct{ Name string }
		UpdatePolicy string `yaml:"updatePolicy"`
		Selector     struct {
			Secret       struct{ Name string }
			GeneratorRef *struct{} `yaml:"generatorRef"`
		}
		DataFrom []struct {
			SourceRef struct {
				GeneratorRef *struct{} `yaml:"generatorRef"`
			} `yaml:"sourceRef"`
		} `yaml:"dataFrom"`
	}
}

func TestGeneratedOpenBaoSeedsPreserveExistingValues(t *testing.T) {
	for _, path := range []string{
		"k8s/bases/infrastructure/openbao/seed",
		"k8s/providers/hetzner/infrastructure",
	} {
		t.Run(path, func(t *testing.T) {
			command := exec.CommandContext(t.Context(), "kubectl", "kustomize", path)
			command.Dir = repositoryRoot()
			raw, err := command.Output()
			if err != nil {
				t.Fatalf("cannot render credential seeds: %v", err)
			}
			if err := checkGeneratedSeedPolicies(raw); err != nil {
				t.Error(err)
			}
		})
	}
}

func checkGeneratedSeedPolicies(raw []byte) error {
	decoder := yaml.NewDecoder(bytes.NewReader(raw))
	type secretKey struct{ namespace, name string }
	generated := make(map[secretKey]bool)
	var pushes []generatedSeedManifest
	for {
		var doc yaml.Node
		if err := decoder.Decode(&doc); err == io.EOF {
			break
		} else if err != nil {
			return err
		}
		var header struct{ Kind string }
		if err := doc.Decode(&header); err != nil {
			return err
		}
		if header.Kind != "PushSecret" && header.Kind != "ExternalSecret" {
			continue
		}
		var credential generatedSeedManifest
		if err := doc.Decode(&credential); err != nil {
			return err
		}
		if credential.Kind == "PushSecret" {
			pushes = append(pushes, credential)
			continue
		}
		name := credential.Spec.Target.Name
		if name == "" {
			name = credential.Metadata.Name
		}
		for _, source := range credential.Spec.DataFrom {
			if source.SourceRef.GeneratorRef != nil {
				generated[secretKey{credential.Metadata.Namespace, name}] = true
			}
		}
	}
	checked := 0
	var problems []error
	for _, push := range pushes {
		source := secretKey{push.Metadata.Namespace, push.Spec.Selector.Secret.Name}
		if push.Spec.Selector.GeneratorRef == nil && !generated[source] {
			continue
		}
		checked++
		if push.Spec.UpdatePolicy == "IfNotExists" {
			continue
		}
		if strings.TrimSpace(push.Metadata.Annotations[seedReplaceReason]) == "" {
			problems = append(problems, fmt.Errorf("generated PushSecret %s/%s must use IfNotExists or record a reason in %s",
				push.Metadata.Namespace, push.Metadata.Name, seedReplaceReason))
		}
	}
	if checked == 0 {
		return errors.New("the rendered manifests contain no generated PushSecrets to verify")
	}
	return errors.Join(problems...)
}

func TestGeneratedSeedPolicyRejectsUnexplainedReplacement(t *testing.T) {
	manifest := `
kind: PushSecret
metadata:
  name: direct-generator
  namespace: openbao
spec:
  selector:
    generatorRef:
      kind: Password
      name: fixture
`
	if err := checkGeneratedSeedPolicies([]byte(manifest)); err == nil {
		t.Fatal("an omitted policy silently replaces an existing value")
	}
	explicit := manifest + "  updatePolicy: Replace\n"
	if err := checkGeneratedSeedPolicies([]byte(explicit)); err == nil {
		t.Fatal("an explicit replacement must record its reason")
	}
	annotation := "  annotations:\n    " + seedReplaceReason + ": fixture documents an intentional replacement\n"
	reviewed := strings.Replace(explicit, "  namespace: openbao\n", "  namespace: openbao\n"+annotation, 1)
	if err := checkGeneratedSeedPolicies([]byte(reviewed)); err != nil {
		t.Fatal(err)
	}
}

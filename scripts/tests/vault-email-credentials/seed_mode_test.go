package emailcredentials_test

import (
	"bytes"
	"io"
	"os/exec"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestProductionRecoveryCannotSeedFromRegeneratedCredentialCaches(t *testing.T) {
	bootstrap := map[string]bool{
		"Password/private-mail-admin":                      true,
		"Password/private-mail-agent":                      true,
		"Password/private-mail-maintainer":                 true,
		"ExternalSecret/private-mail-generated-admin":      true,
		"ExternalSecret/private-mail-generated-agent":      true,
		"ExternalSecret/private-mail-generated-maintainer": true,
	}
	for _, test := range []struct {
		path string
		seed bool
	}{
		{"k8s/bases/infrastructure/stalwart/administration", true},
		{"k8s/providers/hetzner/infrastructure/stalwart/server", false},
	} {
		t.Run(test.path, func(t *testing.T) {
			command := exec.Command("kubectl", "kustomize", test.path)
			command.Dir = repositoryRoot()
			raw, err := command.Output()
			if err != nil {
				t.Fatal("cannot render the declared credential mode")
			}
			decoder := yaml.NewDecoder(bytes.NewReader(raw))
			seeded, readers := map[string]bool{}, map[string]bool{}
			generators := map[string]bool{}
			wanted := map[string]bool{"infrastructure/email/admin": true, "infrastructure/email/maintainer": true, "infrastructure/email/agent": true}
			for {
				var object struct {
					Kind     string
					Metadata struct{ Name, Namespace string }
					Spec     struct {
						UpdatePolicy   string `yaml:"updatePolicy"`
						DeletionPolicy string `yaml:"deletionPolicy"`
						Data           []struct {
							RemoteRef struct{ Key string } `yaml:"remoteRef"`
							Match     struct {
								RemoteRef struct {
									RemoteKey string `yaml:"remoteKey"`
								} `yaml:"remoteRef"`
							}
						}
					}
				}
				if err := decoder.Decode(&object); err == io.EOF {
					break
				} else if err != nil {
					t.Fatal("cannot decode the declared credential mode")
				}
				if object.Metadata.Namespace != "private-mail" {
					continue
				}
				key := object.Kind + "/" + object.Metadata.Name
				if bootstrap[key] {
					if !test.seed {
						t.Fatalf("retained-credential production still prepares bootstrap object %s", key)
					}
					generators[key] = true
				}
				for _, data := range object.Spec.Data {
					if object.Kind == "PushSecret" && wanted[data.Match.RemoteRef.RemoteKey] {
						if !test.seed {
							t.Fatal("restored production can seed a missing durable record from a regenerated cache")
						}
						if seeded[data.Match.RemoteRef.RemoteKey] || object.Spec.UpdatePolicy != "IfNotExists" || object.Spec.DeletionPolicy != "None" {
							t.Fatal("fresh initialization lost its create-only retained seed")
						}
						seeded[data.Match.RemoteRef.RemoteKey] = true
					}
					if object.Kind == "ExternalSecret" && wanted[data.RemoteRef.Key] {
						readers[data.RemoteRef.Key] = true
					}
				}
			}
			if len(readers) != 3 || test.seed && len(seeded) != 3 || !test.seed && len(seeded) != 0 {
				t.Fatal("credential modes lost their complete durable readers or fresh initialization")
			}
			if test.seed && len(generators) != len(bootstrap) {
				t.Fatal("fresh initialization lost a credential generator or generated cache")
			}
		})
	}
}

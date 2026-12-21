package fleetdm

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

// fleetImages includes hook Jobs as well as regular chart workloads.
func fleetImages(value any) []string {
	var images []string
	switch value := value.(type) {
	case map[string]any:
		for key, child := range value {
			if image, ok := child.(string); key == "image" && ok && strings.HasPrefix(image, "fleetdm/fleet:") {
				images = append(images, image)
			}
			images = append(images, fleetImages(child)...)
		}
	case []any:
		for _, child := range value {
			images = append(images, fleetImages(child)...)
		}
	}
	return images
}

// TestPreparationUsesServerImage catches independently updated database and server
// releases in the actual chart output, including the authored post-renderers.
// It uses the release rendered from the production infrastructure overlay.
func TestPreparationUsesServerImage(t *testing.T) {
	helmbin := os.Getenv("FLEETDM_HELM_BIN")
	if helmbin == "" {
		helmbin, _ = exec.LookPath("helm")
	}
	kubectlbin := os.Getenv("FLEETDM_KUBECTL_BIN")
	if kubectlbin == "" {
		kubectlbin, _ = exec.LookPath("kubectl")
	}
	if helmbin == "" || kubectlbin == "" {
		if os.Getenv("FLEETDM_REQUIRE_NATIVE") == "1" {
			t.Fatal("native Helm and kubectl are required")
		}
		t.Skip("native Helm or kubectl is unavailable")
	}
	for _, mode := range []struct {
		name        string
		mysqlActive bool
		mysqlTLS    bool
	}{
		{name: "serving configuration"},
		{name: "MySQL credential generation", mysqlActive: true},
		{name: "MySQL credential generation and TLS", mysqlActive: true, mysqlTLS: true},
	} {
		t.Run(mode.name, func(t *testing.T) {
			testPreparationUsesServerImage(t, helmbin, kubectlbin, mode.mysqlActive, mode.mysqlTLS)
		})
	}
}

func testPreparationUsesServerImage(t *testing.T, helmbin, kubectlbin string, mysqlActive, mysqlTLS bool) {
	t.Helper()
	tree := filepath.Join("..", "..", "..", "k8s")
	root := filepath.Join(tree, "bases", "infrastructure", "fleetdm")
	production := filepath.Join(tree, "providers", "hetzner", "infrastructure")
	if mysqlActive || mysqlTLS {
		dir := t.TempDir()
		var components []string
		if mysqlActive {
			components = append(components, relativeOverlayPath(t, dir, filepath.Join(root, "components", "mysql-credential-generation")))
		}
		if mysqlTLS {
			components = append(components, relativeOverlayPath(t, dir, filepath.Join(root, "components", "mysql-rotation-transport")))
		}
		overlay := struct {
			APIVersion string `yaml:"apiVersion"`
			Kind       string
			Resources  []string
			Components []string
		}{
			APIVersion: "kustomize.config.k8s.io/v1beta1",
			Kind:       "Kustomization",
			Resources:  []string{relativeOverlayPath(t, dir, production)},
			Components: components,
		}
		data, err := yaml.Marshal(overlay)
		if err != nil {
			t.Fatal(err)
		}
		writeFixture(t, filepath.Join(dir, "kustomization.yaml"), string(data), 0o600)
		production = dir
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	manifest, err := exec.CommandContext(ctx, kubectlbin, "kustomize", production).Output()
	if err != nil {
		t.Fatalf("production infrastructure render failed: %v", err)
	}
	decoder := yaml.NewDecoder(bytes.NewReader(manifest))
	var fleetRelease []byte
	var aclScript, credentialScript, mysqlCredentialScript string
	var mysqlStartupScript string
	var mysqlProjectionFound, mysqlTLSCertificateFound bool
	for {
		var resource struct {
			Kind     string
			Metadata struct{ Namespace, Name string }
		}
		var document yaml.Node
		if err := decoder.Decode(&document); err == io.EOF {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		if err := document.Decode(&resource); err != nil {
			t.Fatal(err)
		}
		if resource.Metadata.Namespace != "fleetdm" {
			continue
		}
		switch resource.Kind {
		case "HTTPRoute":
			t.Fatal("Fleet must stay off the public Gateway during setup")
		case "Certificate":
			if resource.Metadata.Name != "fleetdm-mysql-server" {
				continue
			}
			mysqlTLSCertificateFound = true
			assertMySQLServingCertificate(t, &document)
		case "ExternalSecret":
			if resource.Metadata.Name != "mysql" {
				continue
			}
			mysqlProjectionFound = true
			var projection struct {
				Spec struct {
					DataFrom []struct {
						Extract struct{ Key string }
					} `yaml:"dataFrom"`
					Data []struct {
						SecretKey string               `yaml:"secretKey"`
						RemoteRef struct{ Key string } `yaml:"remoteRef"`
					}
				}
			}
			if err := document.Decode(&projection); err != nil {
				t.Fatal(err)
			}
			from, legacy := projection.Spec.DataFrom, false
			for _, mapping := range projection.Spec.Data {
				legacy = legacy || (mapping.SecretKey == "mysql-password" && mapping.RemoteRef.Key == "apps/fleetdm/mysql")
			}
			if (mysqlActive && (len(from) != 1 || from[0].Extract.Key != "apps/fleetdm/mysql-client" || legacy)) ||
				(!mysqlActive && (len(from) != 0 || !legacy)) {
				t.Fatal("Fleet projected a MySQL application credential from the wrong source")
			}
		case "ConfigMap":
			var config struct{ Data map[string]string }
			if err := document.Decode(&config); err != nil {
				t.Fatal(err)
			}
			switch resource.Metadata.Name {
			case "fleetdm-valkey-acl":
				aclScript = config.Data["reconcile.sh"]
			case "fleetdm-cache-credential":
				credentialScript = config.Data["credential.sh"]
			case "fleetdm-mysql-credential":
				mysqlCredentialScript = config.Data["credential.sh"]
			case "fleetdm-mysql-tls-bootstrap":
				mysqlStartupScript = config.Data["start.sh"]
			}
		case "HelmRelease":
			if resource.Metadata.Name != "fleetdm" || fleetRelease != nil {
				t.Fatal("expected one Fleet HelmRelease under production infrastructure")
			}
			fleetRelease, err = yaml.Marshal(&document)
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	if fleetRelease == nil || !mysqlProjectionFound {
		t.Fatal("production infrastructure does not reconcile Fleet")
	}
	if mysqlTLSCertificateFound != mysqlTLS || (mysqlStartupScript != "") != mysqlTLS {
		t.Fatal("Fleet MySQL certificate renewal must be selected by its rollout component")
	}
	if mysqlTLS {
		assertMySQLStartupScripts(t, mysqlStartupScript)
	}
	if aclScript == "" || credentialScript == "" || (mysqlCredentialScript != "") != mysqlActive {
		t.Fatal("production infrastructure is missing Fleet credential scripts")
	}
	fleetRelease = bytes.ReplaceAll(fleetRelease, []byte("${domain}"), []byte("example.invalid"))
	var release struct {
		Spec struct {
			Chart struct {
				Spec struct{ Chart, Version string }
			}
			Values        map[string]any
			PostRenderers []struct {
				Kustomize struct {
					Patches []struct {
						Target map[string]string
						Patch  string
					}
				}
			} `yaml:"postRenderers"`
		}
	}
	if err := yaml.Unmarshal(fleetRelease, &release); err != nil {
		t.Fatal(err)
	}
	if len(release.Spec.PostRenderers) != 1 {
		t.Fatal("multiple post-renderer stages need a separate ordered evaluation")
	}
	b, err := os.ReadFile(filepath.Join(root, "helm-repository.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var repository struct{ Spec struct{ URL string } }
	if err := yaml.Unmarshal(b, &repository); err != nil {
		t.Fatal(err)
	}
	values, err := yaml.Marshal(release.Spec.Values)
	if err != nil {
		t.Fatal(err)
	}
	var patches []map[string]any
	for _, renderer := range release.Spec.PostRenderers {
		for _, patch := range renderer.Kustomize.Patches {
			patches = append(patches, map[string]any{"target": patch.Target, "patch": patch.Patch})
		}
	}
	b, err = os.ReadFile(filepath.Join(root, "pod-disruption-budget.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var budget struct {
		Spec struct {
			Selector struct {
				MatchLabels      map[string]string `yaml:"matchLabels"`
				MatchExpressions []any             `yaml:"matchExpressions"`
			}
		}
	}
	if err := yaml.Unmarshal(b, &budget); err != nil {
		t.Fatal(err)
	}
	if len(budget.Spec.Selector.MatchLabels) == 0 || len(budget.Spec.Selector.MatchExpressions) != 0 {
		t.Fatal("Fleet budget requires a nonempty matchLabels selector; expressions need explicit coverage")
	}
	for _, mode := range []string{"install", "upgrade"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			args := []string{"template", "fleetdm", release.Spec.Chart.Spec.Chart, "--repo", repository.Spec.URL, "--version", release.Spec.Chart.Spec.Version, "--namespace", "fleetdm", "--values", "-"}
			if mode == "upgrade" {
				args = append(args, "--is-upgrade")
			}
			cmd := exec.CommandContext(ctx, helmbin, args...)
			cmd.Stdin = bytes.NewReader(values)
			out, err := cmd.Output()
			if err != nil {
				t.Fatalf("native chart render failed: %v", err)
			}
			decoder := yaml.NewDecoder(bytes.NewReader(out))
			var regular bytes.Buffer
			var chartFleetImages []string
			encoder := yaml.NewEncoder(&regular)
			for {
				var doc map[string]any
				if err := decoder.Decode(&doc); err == io.EOF {
					break
				} else if err != nil {
					t.Fatal(err)
				}
				metadata, _ := doc["metadata"].(map[string]any)
				chartFleetImages = append(chartFleetImages, fleetImages(doc)...)
				annotations, _ := metadata["annotations"].(map[string]any)
				// The release sets postRenderStrategy: nohooks, so Flux post-renders regular manifests, not Helm hooks.
				if doc != nil && annotations["helm.sh/hook"] == nil {
					if err := encoder.Encode(doc); err != nil {
						t.Fatal(err)
					}
				}
			}
			if err := encoder.Close(); err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "chart.yaml"), regular.Bytes(), 0o600); err != nil {
				t.Fatal(err)
			}
			kustomization, err := yaml.Marshal(map[string]any{"apiVersion": "kustomize.config.k8s.io/v1beta1", "kind": "Kustomization", "resources": []string{"chart.yaml"}, "patches": patches})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "kustomization.yaml"), kustomization, 0o600); err != nil {
				t.Fatal(err)
			}
			out, err = exec.CommandContext(ctx, kubectlbin, "kustomize", dir).Output()
			if err != nil {
				t.Fatalf("native chart post-render failed: %v", err)
			}
			decoder = yaml.NewDecoder(bytes.NewReader(out))
			var deployment []byte
			var persistentMySQL, internalCache, valkeyDeployment bool
			for {
				var doc map[string]any
				if err := decoder.Decode(&doc); err == io.EOF {
					break
				} else if err != nil {
					t.Fatal(err)
				}
				metadata, _ := doc["metadata"].(map[string]any)
				if doc["kind"] == "StatefulSet" && metadata["name"] == "fleetdm-mysql" {
					var statefulSet struct {
						Spec struct {
							Template struct {
								Spec struct {
									NodeSelector map[string]string `yaml:"nodeSelector"`
									Containers   []renderedContainer
									Volumes      []renderedCredentialVolume
								}
							}
							VolumeClaimTemplates []struct {
								Spec struct {
									StorageClassName string `yaml:"storageClassName"`
								}
							} `yaml:"volumeClaimTemplates"`
						}
					}
					data, err := yaml.Marshal(doc)
					if err != nil {
						t.Fatal(err)
					}
					if err := yaml.Unmarshal(data, &statefulSet); err != nil {
						t.Fatal(err)
					}
					claims := statefulSet.Spec.VolumeClaimTemplates
					pod := statefulSet.Spec.Template.Spec
					nodeSelector := pod.NodeSelector
					persistentMySQL = len(claims) == 1 &&
						claims[0].Spec.StorageClassName == "longhorn-v2" &&
						nodeSelector["platform.devantler.tech/baseline-worker"] == "true"
					assertMySQLServingTransport(t, pod.Containers, pod.Volumes, mysqlTLS)
				}
				if doc["kind"] == "Service" && metadata["name"] == "fleetdm-valkey" {
					spec, _ := doc["spec"].(map[string]any)
					internalCache = spec["type"] == "ClusterIP"
				}
				if doc["kind"] == "Deployment" && metadata["name"] == "fleetdm-valkey" {
					assertValkeyACLRecovery(t, doc, aclScript)
					valkeyDeployment = true
				}
				if doc["kind"] == "Deployment" && metadata["name"] == "fleet" {
					if deployment != nil {
						t.Fatal("multiple Fleet Deployments rendered")
					}
					deployment, err = yaml.Marshal(doc)
					if err != nil {
						t.Fatal(err)
					}
				}
			}
			if !persistentMySQL || !internalCache || !valkeyDeployment {
				t.Fatal("Fleet needs its Longhorn V2 MySQL volume on baseline workers and an internal Valkey service")
			}
			if deployment == nil {
				t.Fatal("chart rendered no Fleet Deployment")
			}
			var result struct {
				Spec struct {
					Strategy struct {
						Type          string
						RollingUpdate struct {
							MaxSurge       int `yaml:"maxSurge"`
							MaxUnavailable int `yaml:"maxUnavailable"`
						} `yaml:"rollingUpdate"`
					}
					Template struct {
						Metadata struct{ Labels map[string]string }
						Spec     struct {
							Containers     []renderedContainer
							InitContainers []renderedContainer `yaml:"initContainers"`
							Volumes        []renderedCredentialVolume
						}
					}
				}
			}
			if err := yaml.Unmarshal(deployment, &result); err != nil {
				t.Fatal(err)
			}
			if mysqlActive && (result.Spec.Strategy.Type != "RollingUpdate" || result.Spec.Strategy.RollingUpdate.MaxSurge != 1 ||
				result.Spec.Strategy.RollingUpdate.MaxUnavailable != 0) {
				t.Fatal("Fleet must keep the previous replica available while the new credential starts")
			}
			for key, value := range budget.Spec.Selector.MatchLabels {
				actual, exists := result.Spec.Template.Metadata.Labels[key]
				if !exists || actual != value {
					t.Fatalf("Fleet budget does not select the rendered server: label %q", key)
				}
			}
			var server, preparation string
			var running, capture, databaseInit renderedContainer
			for _, container := range result.Spec.Template.Spec.Containers {
				if container.Name == "fleet" {
					server = container.Image
					running = container
				}
			}
			for _, container := range result.Spec.Template.Spec.InitContainers {
				if container.Name == "fleet-cache-credential-init" {
					capture = container
				}
				if container.Name == "fleet-db-init" {
					preparation = container.Image
					databaseInit = container
				}
			}
			if server == "" || preparation == "" || server != preparation {
				t.Fatalf("migration/server release mismatch: preparation=%q server=%q", preparation, server)
			}
			assertFleetCacheGeneration(t, running, capture, credentialScript, mysqlActive)
			if mysqlActive {
				assertFleetMySQLGeneration(t, running, databaseInit, result.Spec.Template.Spec.InitContainers, result.Spec.Template.Spec.Volumes, mysqlCredentialScript)
			} else if strings.Join(databaseInit.Command, " ") != "fleet prepare db" {
				t.Fatal("latent MySQL cutover must preserve the serving preparation command")
			}
			for _, image := range chartFleetImages {
				if image != server {
					t.Fatalf("charted Fleet workload image %q differs from server %q", image, server)
				}
			}
		})
	}
}

func relativeOverlayPath(t *testing.T, dir, path string) string {
	t.Helper()
	absolute, err := filepath.Abs(path)
	if err != nil {
		t.Fatal(err)
	}
	relative, err := filepath.Rel(dir, absolute)
	if err != nil {
		t.Fatal(err)
	}
	return relative
}

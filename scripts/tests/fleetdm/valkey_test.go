package fleetdm

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

func assertValkeyACLRecovery(t *testing.T, doc map[string]any) {
	t.Helper()
	var deployment struct {
		Spec struct {
			Template struct {
				Spec struct {
					Volumes []struct {
						Name   string
						Secret struct {
							SecretName string `yaml:"secretName"`
						}
					}
					InitContainers []struct {
						Name         string
						Command      []string
						Args         []string
						VolumeMounts []struct {
							Name      string
							MountPath string `yaml:"mountPath"`
							ReadOnly  bool   `yaml:"readOnly"`
						} `yaml:"volumeMounts"`
					} `yaml:"initContainers"`
				}
			}
		}
	}
	data, err := yaml.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal(data, &deployment); err != nil {
		t.Fatal(err)
	}
	pod := deployment.Spec.Template.Spec
	projectsACL := false
	for _, volume := range pod.Volumes {
		projectsACL = projectsACL || (volume.Name == "valkey-users-secret" && volume.Secret.SecretName == "redis-acl")
	}
	if !projectsACL {
		t.Fatal("Valkey must mount its own atomic credential projection")
	}
	for _, init := range pod.InitContainers {
		if init.Name != "fleetdm-valkey-init" {
			continue
		}
		mounted := false
		for _, mount := range init.VolumeMounts {
			mounted = mounted || (mount.Name == "valkey-users-secret" && mount.MountPath == "/valkey-users-secret" && mount.ReadOnly)
		}
		if !mounted || strings.Join(init.Command, " ") != "/bin/sh -ec" || len(init.Args) != 6 ||
			init.Args[2] != "/scripts/init.sh" || init.Args[3] != "/valkey-users-secret/redis-secondary-password-sha256" ||
			init.Args[4] != "/etc/valkey/users.acl" || init.Args[5] != "/valkey-users-secret/redis-password" {
			t.Fatal("rendered Valkey init must read the secondary digest and wrap the chart ACL setup")
		}
		assertACLInit(t, init.Args[0])
		return
	}
	t.Fatal("rendered Valkey is missing its ACL initializer")
}

func assertACLInit(t *testing.T, script string) {
	t.Helper()
	primary := "user default on #" + strings.Repeat("a", 64) + " ~* &* +@all"
	secondary := strings.Repeat("b", 64)
	for _, test := range []struct {
		name, digest, want, failure string
		missingActive               bool
	}{
		{name: "active only", want: primary},
		{name: "overlap rebuild", digest: secondary, want: primary + " #" + secondary},
		{name: "invalid ACL input", digest: secondary + "\n+@admin", failure: "Invalid Fleet Valkey secondary ACL digest"},
		{name: "missing active password", missingActive: true, failure: "Missing Fleet Valkey active password"},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			chartInit := filepath.Join(dir, "chart-init")
			acl := filepath.Join(dir, "users.acl")
			digest := filepath.Join(dir, "secondary-digest")
			active := filepath.Join(dir, "active-password")
			fixture := "#!/bin/sh\nprintf '%s\\n' \"$CHART_ACL\" > \"$CHART_ACL_FILE\"\n"
			if err := os.WriteFile(chartInit, []byte(fixture), 0o700); err != nil {
				t.Fatal(err)
			}
			if test.digest != "" {
				if err := os.WriteFile(digest, []byte(test.digest), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if !test.missingActive {
				if err := os.WriteFile(active, []byte("fixture-password"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, "/bin/sh", "-ec", script, "fleet-valkey-init", chartInit, digest, acl, active)
			cmd.Env = append(os.Environ(), "CHART_ACL="+primary, "CHART_ACL_FILE="+acl)
			output, err := cmd.CombinedOutput()
			if test.failure != "" {
				if err == nil || !strings.Contains(string(output), test.failure) {
					t.Fatalf("expected validation failure, got %v: %s", err, output)
				}
				return
			}
			if err != nil {
				t.Fatalf("ACL init failed: %v: %s", err, output)
			}
			contents, err := os.ReadFile(acl)
			if err != nil || string(contents) != test.want+"\n" {
				t.Fatalf("unexpected rebuilt ACL: %v", err)
			}
		})
	}
}

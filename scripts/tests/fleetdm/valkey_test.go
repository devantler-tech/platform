package fleetdm

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

type renderedContainer struct {
	Name, Image              string
	Command                  []string
	Args                     []string
	TerminationMessagePolicy string `yaml:"terminationMessagePolicy"`
	Env                      []struct{ Name string }
	VolumeMounts             []struct {
		Name      string
		MountPath string `yaml:"mountPath"`
		ReadOnly  bool   `yaml:"readOnly"`
	} `yaml:"volumeMounts"`
}

func assertValkeyACLRecovery(t *testing.T, doc map[string]any, script string) {
	t.Helper()
	var deployment struct {
		Spec struct {
			Template struct {
				Spec struct {
					AutomountServiceAccountToken *bool `yaml:"automountServiceAccountToken"`
					Volumes                      []struct {
						Name   string
						Secret struct {
							SecretName string `yaml:"secretName"`
						}
						ConfigMap struct{ Name string } `yaml:"configMap"`
					}
					InitContainers []renderedContainer `yaml:"initContainers"`
					Containers     []renderedContainer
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
	if pod.AutomountServiceAccountToken == nil || *pod.AutomountServiceAccountToken {
		t.Fatal("the cache and ACL reloader do not require a Kubernetes API token")
	}
	var projectsACL, mountsScript bool
	for _, volume := range pod.Volumes {
		projectsACL = projectsACL || (volume.Name == "valkey-users-secret" && volume.Secret.SecretName == "redis-acl")
		mountsScript = mountsScript || (volume.Name == "acl-scripts" && volume.ConfigMap.Name == "fleetdm-valkey-acl")
	}
	if !projectsACL || !mountsScript {
		t.Fatal("Valkey must mount its atomic ACL projection and the reconciliation script")
	}
	validate := func(container renderedContainer, args ...string) {
		t.Helper()
		if !slices.Equal(container.Command, []string{"/bin/sh", "/valkey-acl/reconcile.sh"}) || !slices.Equal(container.Args, args) {
			t.Fatalf("unexpected rendered command for %s", container.Name)
		}
		for name, path := range map[string]string{"acl-scripts": "/valkey-acl", "valkey-users-secret": "/valkey-users-secret", "valkey-acl": "/etc/valkey"} {
			found := false
			for _, mount := range container.VolumeMounts {
				found = found || (mount.Name == name && mount.MountPath == path && mount.ReadOnly == (name != "valkey-acl"))
			}
			if !found {
				t.Fatalf("%s is missing the expected %s mount", container.Name, name)
			}
		}
	}
	var startupImage, reloadImage string
	for _, container := range pod.InitContainers {
		if container.Name == "fleetdm-valkey-init" {
			validate(container, "init", "/valkey-users-secret", "/etc/valkey", "/scripts/init.sh")
			startupImage = container.Image
		}
	}
	for _, container := range pod.Containers {
		if container.Name == "acl-reloader" {
			validate(container, "watch", "/valkey-users-secret", "/etc/valkey")
			reloadImage = container.Image
		}
	}
	if startupImage == "" || startupImage != reloadImage {
		t.Fatal("Valkey's init and reload containers must use the same release")
	}
	assertACLInit(t, script)
}

func assertACLInit(t *testing.T, script string) {
	t.Helper()
	const primary = "fixture-current-password"
	secondary := strings.Repeat("b", 64)
	for _, test := range []struct {
		name, digest string
		invalid      bool
		missing      bool
	}{
		{name: "active only"},
		{name: "overlap rebuild", digest: secondary},
		{name: "invalid ACL input", digest: secondary + "\n+@admin", invalid: true},
		{name: "missing active password", missing: true, invalid: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			entrypoint := filepath.Join(dir, "reconcile.sh")
			writeFixture(t, entrypoint, script, 0o600)
			chartInit := filepath.Join(dir, "chart-init")
			writeFixture(t, chartInit, "#!/bin/sh\nexit 0\n", 0o700)
			publishProjection(t, dir, "..2026-initial", primary, test.digest, test.missing)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			output, err := exec.CommandContext(ctx, "/bin/sh", entrypoint, "init", dir, dir, chartInit).CombinedOutput()
			if test.invalid {
				if err == nil || !strings.Contains(string(output), "credential projection is invalid") {
					t.Fatalf("expected validation failure, got %v: %s", err, output)
				}
				return
			}
			if err != nil {
				t.Fatalf("ACL init failed: %v: %s", err, output)
			}
			assertACLContents(t, dir, primary, test.digest)
			if test.digest == "" {
				assertACLReload(t, dir, entrypoint, primary, secondary)
			}
		})
	}
}

func assertACLContents(t *testing.T, dir, primary, secondary string) {
	t.Helper()
	token, err := os.ReadFile(filepath.Join(dir, "reload-password"))
	if _, hexErr := hex.DecodeString(string(token)); err != nil || len(token) != 64 || hexErr != nil {
		t.Fatal("expected a per-pod reload token")
	}
	overlap := ""
	if secondary != "" {
		overlap = " #" + secondary
	}
	expected := fmt.Sprintf("user default on #%x%s ~* &* +@all -acl -config|set -config|rewrite\nuser fleet-acl-reloader on #%x -@all +acl|load\n",
		sha256.Sum256([]byte(primary)), overlap, sha256.Sum256(token))
	data, err := os.ReadFile(filepath.Join(dir, "users.acl"))
	if err != nil || string(data) != expected {
		t.Fatal("unexpected cache ACL or reload permissions")
	}
}

func assertACLReload(t *testing.T, dir, entrypoint, primary, secondary string) {
	t.Helper()
	// Stop the loop after its first iteration and test the file left after a
	// rejected reload, then test successful acceptance on a restarted worker.
	writeFixture(t, filepath.Join(dir, "sleep"), "#!/bin/sh\nexit 1\n", 0o700)
	writeFixture(t, filepath.Join(dir, "valkey-cli"), "#!/bin/sh\n[ -n \"$VALKEYCLI_AUTH\" ] || exit 1\n[ \"$RELOAD_RESULT\" = OK ] || exit 1\nprintf 'OK\\n'\n", 0o700)
	publishProjection(t, dir, "..2026-overlap", primary, secondary, false)
	for _, result := range []string{"ERROR", "OK"} {
		ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
		cmd := exec.CommandContext(ctx, "/bin/sh", entrypoint, "watch", dir, dir)
		cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "RELOAD_RESULT="+result)
		output, err := cmd.CombinedOutput()
		cancel()
		if err == nil || ctx.Err() == context.DeadlineExceeded {
			t.Fatalf("fixture did not complete a single ACL reload: %v: %s", err, output)
		}
		if result == "ERROR" {
			assertACLContents(t, dir, primary, "")
		} else {
			assertACLContents(t, dir, primary, secondary)
		}
	}
}

func publishProjection(t *testing.T, dir, revision, primary, secondary string, missing bool) {
	t.Helper()
	projected := filepath.Join(dir, revision)
	if err := os.Mkdir(projected, 0o700); err != nil {
		t.Fatal(err)
	}
	if !missing {
		writeFixture(t, filepath.Join(projected, "redis-password"), primary, 0o600)
	}
	if secondary != "" {
		writeFixture(t, filepath.Join(projected, "redis-secondary-password-sha256"), secondary, 0o600)
	}
	switchProjection(t, dir, revision)
}

func switchProjection(t *testing.T, dir, revision string) {
	t.Helper()
	link := filepath.Join(dir, "..data-tmp")
	if err := os.Symlink(revision, link); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(link, filepath.Join(dir, "..data")); err != nil {
		t.Fatal(err)
	}
}

func writeFixture(t *testing.T, file, contents string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(file, []byte(contents), mode); err != nil {
		t.Fatal(err)
	}
}

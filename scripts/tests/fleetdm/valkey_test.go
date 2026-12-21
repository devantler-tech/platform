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
	SecurityContext          struct {
		AllowPrivilegeEscalation *bool `yaml:"allowPrivilegeEscalation"`
		RunAsNonRoot             bool  `yaml:"runAsNonRoot"`
		Capabilities             struct{ Drop []string }
	} `yaml:"securityContext"`
	VolumeMounts []struct {
		Name      string
		MountPath string `yaml:"mountPath"`
		ReadOnly  bool   `yaml:"readOnly"`
		SubPath   string `yaml:"subPath"`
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
			security := container.SecurityContext
			if security.AllowPrivilegeEscalation == nil || *security.AllowPrivilegeEscalation || !security.RunAsNonRoot || !slices.Contains(security.Capabilities.Drop, "ALL") {
				t.Fatal("Valkey init must meet restricted Pod Security admission")
			}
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
		required     bool
		activeOnly   bool
	}{
		{name: "active only"},
		{name: "overlap rebuild", digest: secondary, required: true},
		{name: "malformed legacy overlap", digest: secondary + "\n+@admin", activeOnly: true},
		{name: "malformed managed overlap", digest: secondary + "\n+@admin", required: true, invalid: true},
		{name: "missing managed overlap", required: true, invalid: true},
		{name: "duplicate managed password", digest: fmt.Sprintf("%x", sha256.Sum256([]byte(primary))), required: true, invalid: true},
		{name: "missing active password", missing: true, invalid: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			entrypoint := filepath.Join(dir, "reconcile.sh")
			writeFixture(t, entrypoint, script, 0o600)
			chartInit := filepath.Join(dir, "chart-init")
			writeFixture(t, chartInit, "#!/bin/sh\nexit 0\n", 0o700)
			publishProjection(t, dir, "..2026-initial", primary, test.digest, test.missing)
			if test.required {
				writeFixture(t, filepath.Join(dir, "..2026-initial", "redis-overlap-required"), "true", 0o600)
			}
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
			digest := test.digest
			if test.activeOnly {
				digest = ""
			}
			assertACLContents(t, dir, primary, digest)
			if test.name == "active only" {
				t.Run("interrupted file replacement", func(t *testing.T) {
					assertACLStartupRecovery(t, script, primary)
				})
				t.Run("lost reload acknowledgement", func(t *testing.T) {
					assertACLAmbiguousReload(t, script, primary)
				})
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
	writeFixture(t, filepath.Join(dir, "sleep"), "#!/bin/sh\nexit 92\n", 0o700)
	writeFixture(t, filepath.Join(dir, "valkey-cli"), "#!/bin/sh\n[ -n \"$VALKEYCLI_AUTH\" ] || exit 1\nif [ \"$RELOAD_RESULT\" = OK ]; then printf 'OK\\n'; else printf 'ERR invalid fixture ACL\\n' >&2; exit 1; fi\n", 0o700)
	publishProjection(t, dir, "..2026-overlap", primary, secondary, false)
	for _, result := range []string{"ERROR", "OK"} {
		runACLWatch(t, dir, entrypoint, "RELOAD_RESULT="+result)
		if result == "ERROR" {
			assertACLContents(t, dir, primary, "")
		} else {
			assertACLContents(t, dir, primary, secondary)
		}
	}
}

func initACLWatchFixture(t *testing.T, script, primary string) (dir, entrypoint, workingACL string) {
	t.Helper()
	dir = t.TempDir()
	entrypoint = filepath.Join(dir, "reconcile.sh")
	writeFixture(t, entrypoint, script, 0o600)
	chartInit := filepath.Join(dir, "chart-init")
	writeFixture(t, chartInit, "#!/bin/sh\nexit 0\n", 0o700)
	publishProjection(t, dir, "..2026-active", primary, "", false)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	output, err := exec.CommandContext(ctx, "/bin/sh", entrypoint, "init", dir, dir, chartInit).CombinedOutput()
	if err != nil {
		t.Fatalf("ACL fixture init failed: %v: %s", err, output)
	}
	acl, err := os.ReadFile(filepath.Join(dir, "users.acl"))
	if err != nil {
		t.Fatal(err)
	}
	writeFixture(t, filepath.Join(dir, "sleep"), "#!/bin/sh\nexit 92\n", 0o700)
	return dir, entrypoint, string(acl)
}

func assertACLStartupRecovery(t *testing.T, script, primary string) {
	t.Helper()
	dir, entrypoint, workingACL := initACLWatchFixture(t, script, primary)
	writeFixture(t, filepath.Join(dir, "previous.acl"), workingACL, 0o400)
	writeFixture(t, filepath.Join(dir, "next.acl"), "bad-acl\n", 0o400)
	if err := os.Rename(filepath.Join(dir, "next.acl"), filepath.Join(dir, "users.acl")); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, filepath.Join(dir, "valkey-cli"), `#!/bin/sh
if grep -qx bad-acl "$FIXTURE_DIR/users.acl"; then
  printf 'ERR invalid fixture ACL\n' >&2
  exit 1
fi
cat "$FIXTURE_DIR/users.acl" > "$FIXTURE_DIR/live.acl" && printf 'OK\n'
`, 0o700)
	publishProjection(t, dir, "..2026-invalid", primary, "invalid", false)
	runACLWatch(t, dir, entrypoint)
	assertACLConfirmed(t, dir, primary, workingACL)
}

func assertACLAmbiguousReload(t *testing.T, script, primary string) {
	t.Helper()
	const successor = "fixture-successor-password"
	dir, entrypoint, workingACL := initACLWatchFixture(t, script, primary)
	writeFixture(t, filepath.Join(dir, "valkey-cli"), `#!/bin/sh
case "$RELOAD_RESULT" in
  lost-after-apply)
    # Apply once, then leave Valkey on the replacement until a later retry.
    [ ! -f "$FIXTURE_DIR/live.acl" ] || exit 1
    cat "$FIXTURE_DIR/users.acl" > "$FIXTURE_DIR/live.acl" || exit 1
    exit 1 ;;
  *) cat "$FIXTURE_DIR/users.acl" > "$FIXTURE_DIR/live.acl" && printf 'OK\n' ;;
esac
`, 0o700)
	publishProjection(t, dir, "..2026-candidate", successor, "", false)
	runACLWatch(t, dir, entrypoint, "RELOAD_RESULT=lost-after-apply")
	assertACLContents(t, dir, successor, "")
	live, err := os.ReadFile(filepath.Join(dir, "live.acl"))
	if err != nil || !strings.Contains(string(live), fmt.Sprintf("%x", sha256.Sum256([]byte(successor)))) {
		t.Fatal("the fixture did not apply the replacement before losing the response")
	}
	backup, err := os.ReadFile(filepath.Join(dir, "previous.acl"))
	if err != nil || string(backup) != workingACL {
		t.Fatal("a missing acknowledgement must preserve the confirmed ACL")
	}
	publishProjection(t, dir, "..2026-invalid", primary, "invalid", false)
	runACLWatch(t, dir, entrypoint)
	assertACLConfirmed(t, dir, successor, string(live))
}

func runACLWatch(t *testing.T, dir, entrypoint string, extraEnv ...string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/sh", entrypoint, "watch", dir, dir)
	cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "FIXTURE_DIR="+dir)
	cmd.Env = append(cmd.Env, extraEnv...)
	output, err := cmd.CombinedOutput()
	if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 92 {
		t.Fatalf("fixture did not complete its ACL reload iteration: %v: %s", err, output)
	}
}

func assertACLConfirmed(t *testing.T, dir, primary, workingACL string) {
	t.Helper()
	assertACLContents(t, dir, primary, "")
	live, err := os.ReadFile(filepath.Join(dir, "live.acl"))
	if err != nil || string(live) != workingACL {
		t.Fatal("Valkey does not have the confirmed ACL")
	}
	if _, err := os.Stat(filepath.Join(dir, "previous.acl")); !os.IsNotExist(err) {
		t.Fatal("the recovery copy remains after Valkey confirmed the ACL")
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

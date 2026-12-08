// Package unsealstdin checks that every shell path that unseals OpenBao hands
// the unseal key to `bao` on standard input, never as one of its arguments.
//
// The scripts feed that pipe with the shell's builtin printf, so no other
// process gets the key as an argument either. That part rests on the images'
// shell (Alpine busybox ash, built with CONFIG_ASH_PRINTF=y), not on this test:
// it runs the scripts under the host's sh and sees only `bao`'s arguments.
package unsealstdin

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

const (
	temporaryKey = "synthetic-temporary-key"
	storedKey    = "synthetic-stored-key"
	unsealCall   = "write sys/unseal key=-"
)

// fakeBao stands in for the OpenBao CLI. `bao status` answers from a state
// file; every other call appends BAO_ADDR and its arguments to `calls`, and an
// unseal call appends its exact standard input, then a newline, to `stdin`.
// REJECT=true makes every unseal fail as a wrong key does.
const fakeBao = `#!/bin/sh
state=$(cat "$FIXTURE/state")
if [ "$1" = status ]; then
  case "$state" in
    empty) printf '{\n  "initialized": false,\n  "sealed": true\n}\n'; exit 2 ;;
    sealed) printf '{\n  "initialized": true,\n  "sealed": true\n}\n'; exit 2 ;;
    *) printf '{\n  "initialized": true,\n  "sealed": false,\n  "ha_mode": "active"\n}\n'; exit 0 ;;
  esac
fi
printf '%s %s\n' "${BAO_ADDR:-unset}" "$*" >> "$FIXTURE/calls"
case "$*" in
  "operator init -key-shares=1 -key-threshold=1")
    printf 'Unseal Key 1: %s\nInitial Root Token: synthetic-temporary-root\n' "$TEMPORARY_KEY"
    echo sealed > "$FIXTURE/state" ;;
  "write sys/unseal key=-")
    cat >> "$FIXTURE/stdin"
    printf '\n' >> "$FIXTURE/stdin"
    [ "$REJECT" != true ] || exit 2
    echo unsealed > "$FIXTURE/state" ;;
  "operator raft snapshot restore -force "*)
    echo sealed > "$FIXTURE/state" ;;
  *) exit 97 ;;
esac
`

type result struct {
	output string
	err    error
	calls  []string
	stdin  string
}

// run executes one manifest script against fakeBao, with the container paths
// it reads moved into a temporary directory.
func run(t *testing.T, script, state string, reject, snapshot bool) result {
	t.Helper()
	dir := t.TempDir()
	write := func(name, body string, mode os.FileMode) {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), mode); err != nil {
			t.Fatal(err)
		}
	}
	write("bin/bao", fakeBao, 0o700)
	write("bin/sleep", "#!/bin/sh\n", 0o700)
	write("state", state+"\n", 0o600)
	write("keys/unseal-key", storedKey, 0o600)
	write("keys/root-token", "synthetic-stored-root", 0o600)
	if err := os.Mkdir(filepath.Join(dir, "shared"), 0o700); err != nil {
		t.Fatal(err)
	}
	if snapshot {
		write("snapshots/openbao-20260101-000000.snap", "synthetic-snapshot", 0o600)
	}
	body := strings.NewReplacer(
		"/openbao/unseal/", dir+"/keys/",
		"/shared/", dir+"/shared/",
		"/snapshots/", dir+"/snapshots/",
	).Replace(script)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "-ec", body)
	cmd.WaitDelay = 500 * time.Millisecond
	cmd.Env = []string{
		"PATH=" + dir + "/bin:/usr/bin:/bin",
		"FIXTURE=" + dir,
		"TEMPORARY_KEY=" + temporaryKey,
		"REJECT=" + map[bool]string{true: "true", false: "false"}[reject],
		"openbao_replicas=1",
	}
	output, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		t.Fatalf("the script did not finish: %s", output)
	}
	calls, readErr := os.ReadFile(filepath.Join(dir, "calls"))
	if readErr != nil && !os.IsNotExist(readErr) {
		t.Fatal(readErr)
	}
	stdin, readErr := os.ReadFile(filepath.Join(dir, "stdin"))
	if readErr != nil && !os.IsNotExist(readErr) {
		t.Fatal(readErr)
	}
	r := result{output: string(output), err: err, stdin: string(stdin)}
	for _, line := range strings.Split(strings.TrimSpace(string(calls)), "\n") {
		if line != "" {
			r.calls = append(r.calls, line)
		}
	}
	for _, line := range r.calls {
		if strings.Contains(line, temporaryKey) || strings.Contains(line, storedKey) {
			t.Fatalf("an unseal key was passed to bao as an argument: %q", line)
		}
	}
	if strings.Contains(r.output, temporaryKey) || strings.Contains(r.output, storedKey) {
		t.Fatalf("an unseal key reached the script's output: %s", r.output)
	}
	return r
}

func repeat(line string, count int) []string {
	lines := make([]string, count)
	for i := range lines {
		lines[i] = line
	}
	return lines
}

func equal(t *testing.T, what string, got, want []string) {
	t.Helper()
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("%s:\n got %q\nwant %q", what, got, want)
	}
}

func readYAML(t *testing.T, path string, into any) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal(data, into); err != nil {
		t.Fatal(err)
	}
}

func TestServerHookUnsealsOnStdin(t *testing.T) {
	var release struct {
		Spec struct {
			Values struct {
				Server struct {
					PostStart []string `yaml:"postStart"`
				}
			}
		}
	}
	readYAML(t, "../../../k8s/bases/infrastructure/controllers/openbao/helm-release.yaml", &release)
	hook := release.Spec.Values.Server.PostStart
	if len(hook) != 3 || hook[0] != "/bin/sh" {
		t.Fatalf("postStart shell entrypoint missing: %q", hook)
	}
	call := "http://127.0.0.1:8200 " + unsealCall

	t.Run("sealed", func(t *testing.T) {
		r := run(t, hook[2], "sealed", false, false)
		if r.err != nil {
			t.Fatalf("hook failed: %v\n%s", r.err, r.output)
		}
		equal(t, "calls", r.calls, []string{call})
		if r.stdin != storedKey+"\n" {
			t.Fatalf("the unseal call did not read exactly the stored key on stdin: %q", r.stdin)
		}
	})

	// A rejected key is retried and never fails the hook (`|| true`).
	t.Run("rejected", func(t *testing.T) {
		r := run(t, hook[2], "sealed", true, false)
		if r.err != nil {
			t.Fatalf("a rejected unseal must not fail the hook: %v\n%s", r.err, r.output)
		}
		equal(t, "calls", r.calls, repeat(call, 24))
	})
}

func TestConfigJobUnsealsOnStdin(t *testing.T) {
	var job struct {
		Spec struct {
			Template struct {
				Spec struct {
					InitContainers []struct {
						Name    string
						Command []string
					} `yaml:"initContainers"`
				}
			}
		}
	}
	readYAML(t, "../../../k8s/bases/infrastructure/openbao/config/job.yaml", &job)
	var script string
	for _, container := range job.Spec.Template.Spec.InitContainers {
		if container.Name == "vault-init" && len(container.Command) == 3 {
			script = container.Command[2]
		}
	}
	if script == "" {
		t.Fatal("vault-init shell entrypoint missing")
	}
	const addr = "http://openbao-0.openbao-internal:8200 "
	initCall := addr + "operator init -key-shares=1 -key-threshold=1"
	call := addr + unsealCall

	// Snapshot restore: unseal with the temporary key, restore, then unseal
	// with the stored key.
	t.Run("restore", func(t *testing.T) {
		r := run(t, script, "empty", false, true)
		if r.err != nil {
			t.Fatalf("job failed: %v\n%s", r.err, r.output)
		}
		if len(r.calls) != 4 || !strings.HasPrefix(r.calls[2], addr+"operator raft snapshot restore -force ") {
			t.Fatalf("unexpected restore calls: %q", r.calls)
		}
		equal(t, "calls", []string{r.calls[0], r.calls[1], r.calls[3]}, []string{initCall, call, call})
		if r.stdin != temporaryKey+"\n"+storedKey+"\n" {
			t.Fatalf("the unseal calls did not read exactly the temporary and stored keys on stdin: %q", r.stdin)
		}
	})

	// A rejected temporary key still stops the Job at once: before the
	// restore, and before it starts waiting for a leader.
	t.Run("restore-temporary-key-rejected", func(t *testing.T) {
		r := run(t, script, "empty", true, true)
		if r.err == nil || strings.Contains(r.output, "never became the active node") {
			t.Fatalf("a rejected temporary key must stop the Job at once: %v\n%s", r.err, r.output)
		}
		equal(t, "calls", r.calls, []string{initCall, call})
		if r.stdin != temporaryKey+"\n" {
			t.Fatalf("the unseal call did not read exactly the temporary key on stdin: %q", r.stdin)
		}
	})

	t.Run("initialized", func(t *testing.T) {
		r := run(t, script, "sealed", false, false)
		if r.err != nil {
			t.Fatalf("job failed: %v\n%s", r.err, r.output)
		}
		equal(t, "calls", r.calls, []string{call})
		if r.stdin != storedKey+"\n" {
			t.Fatalf("the unseal call did not read exactly the stored key on stdin: %q", r.stdin)
		}
	})

	// A rejected stored key is logged and retried; the Job then fails when no
	// pod is unsealed.
	t.Run("initialized-key-rejected", func(t *testing.T) {
		r := run(t, script, "sealed", true, false)
		if r.err == nil || !strings.Contains(r.output, "WARNING: unseal of openbao-0 failed") ||
			!strings.Contains(r.output, "no pod could be unsealed") {
			t.Fatalf("a rejected stored key must warn on each attempt and fail the Job: %v\n%s", r.err, r.output)
		}
		equal(t, "calls", r.calls, repeat(call, 36))
	})
}

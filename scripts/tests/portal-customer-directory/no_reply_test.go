package portaldirectory

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// noReplyFixture runs the committed sender test against a fictional API. Its
// Secret keeps a resourceVersion and refuses a stale write, as the API server does.
type noReplyFixture struct {
	t   *testing.T
	dir string
}

const noReplyHarness = `set -euo pipefail
dir=$1; NO_REPLY_TEST_NONCE=$2; mode=$3
work=$dir/work; mkdir -p "$work"; rm -f "$work/response"
ZITADEL_URL=http://fixture ZITADEL_HOST=fixture ADMIN_EMAIL=recipient@example.invalid
smtp_id=provider-1 smtp_user=fixture-user smtp_sender=no-reply@example.invalid smtp_host=smtp.example.invalid:587
changes=()
log() { printf '%s\n' "$*"; }
fail() { printf 'FAILED: %s\n' "$*" >&2; exit 1; }
secret_json() {
  [[ $mode != unreadable ]] || return 1
  cat "$dir/secret"
  # Another run writes the Secret between this run's read and its write.
  if [[ $mode == race && ! -e $dir/raced ]]; then
    touch "$dir/raced"
    jq '.metadata.resourceVersion = "2"' "$dir/secret" >"$dir/next"
    mv "$dir/next" "$dir/secret"
  fi
}
patch_secret() {
  [[ $mode != ignored ]] || return 0
  jq -e --argjson p "$1" '.metadata.resourceVersion == ($p.metadata.resourceVersion // .metadata.resourceVersion)' "$dir/secret" >/dev/null ||
    fail "conflict"
  jq --argjson p "$1" '. * $p | .metadata.resourceVersion = "9"' "$dir/secret" >"$dir/next"
  mv "$dir/next" "$dir/secret"
}
curl() {
  local url=${!#} body=''
  while (($#)); do
    [[ $1 != --data-binary ]] || body=$2
    shift
  done
  printf '%s %s\n' "$url" "$(jq -cS . <<<"$body")" >>"$dir/sent"
  local detail='for recipient@example.invalid of arn:fixture'
  case "$url:$mode" in
    */provider-1/_test:send-fails) printf '{"message":"554 refused %s"}' "$detail" >"$work/response"; printf 500 ;;
    */provider-1/_test:timeout) printf 000; return 28 ;;
    */provider-1/_test:*) printf '{}' >"$work/response"; printf 200 ;;
    */smtp/_test:policy-broken) printf '{}' >"$work/response"; printf 200 ;;
    */smtp/_test:other-error) printf '{"message":"535 login %s"}' "$detail" >"$work/response"; printf 500 ;;
    */smtp/_test:*) printf '{"message":"554 Access denied: %s"}' "$detail" >"$work/response"; printf 500 ;;
    *) exit 40 ;;
  esac
}
`

func newNoReplyFixture(t *testing.T) noReplyFixture {
	t.Helper()
	f := noReplyFixture{t, t.TempDir()}
	if err := os.WriteFile(filepath.Join(f.dir, "secret"), []byte(`{"metadata":{"resourceVersion":"1","annotations":{"kept":"x"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f noReplyFixture) run(nonce, mode string) (string, error) {
	f.t.Helper()
	script := strings.Join([]string{noReplyHarness, producerFunction(f.t, "smtp_test"), producerFunction(f.t, "test_no_reply_sender"), "test_no_reply_sender"}, "\n")
	// The only executable input is the trusted repository's actual sender test.
	output, err := exec.Command("bash", "-c", script, "fixture", f.dir, nonce, mode).CombinedOutput()
	for _, leak := range []string{"recipient@", "fixture-user", "arn:fixture", "simulator"} {
		if strings.Contains(string(output), leak) {
			f.t.Fatalf("output names %q: %s", leak, output)
		}
	}
	return string(output), err
}

func (f noReplyFixture) sent(path string) int {
	f.t.Helper()
	data, err := os.ReadFile(filepath.Join(f.dir, "sent"))
	if err != nil && !os.IsNotExist(err) {
		f.t.Fatal(err)
	}
	return strings.Count(string(data), "http://fixture/admin/v1/smtp/"+path+" ")
}

func TestNoReplySenderDoesNothingWithoutANonce(t *testing.T) {
	f := newNoReplyFixture(t)
	if output, err := f.run("", "ok"); err != nil || output != "" || f.sent("provider-1/_test") != 0 {
		t.Fatalf("disarmed test acted: %q %v", output, err)
	}
}

func TestNoReplySenderSendsOncePerNonceAndProvesTheRefusal(t *testing.T) {
	f := newNoReplyFixture(t)
	for _, want := range []string{"SES refused another sender", "done earlier", "done earlier"} {
		output, err := f.run("test-2026-12", "ok")
		if err != nil || !strings.Contains(output, want) {
			t.Fatalf("%q %v, want %q", output, err, want)
		}
	}
	sent, err := os.ReadFile(filepath.Join(f.dir, "sent"))
	if err != nil {
		t.Fatal(err)
	}
	const want = `http://fixture/admin/v1/smtp/provider-1/_test {"receiverAddress":"recipient@example.invalid"}
http://fixture/admin/v1/smtp/_test {"host":"smtp.example.invalid:587","id":"provider-1","receiverAddress":"success@simulator.amazonses.com","senderAddress":"refused-sender@example.invalid","senderName":"Refusal test","tls":true,"user":"fixture-user"}
`
	if string(sent) != want {
		t.Fatalf("expected one mail and one refusal test, got: %s", sent)
	}
	if _, err := f.run("test-2027-01", "ok"); err != nil || f.sent("provider-1/_test") != 2 {
		t.Fatalf("a new value must send one more mail: %v", err)
	}
}

func TestNoReplySenderNeverRepeatsAFailedTest(t *testing.T) {
	for _, mode := range []string{"send-fails", "timeout", "policy-broken", "other-error"} {
		t.Run(mode, func(t *testing.T) {
			f := newNoReplyFixture(t)
			output, err := f.run("test-2026-12", mode)
			if err == nil || mode == "policy-broken" && !strings.Contains(output, "FAILED: no-reply test test-2026-12: SES accepted another sender") {
				t.Fatalf("failure was not reported: %s", output)
			}
			if output, err := f.run("test-2026-12", "ok"); err != nil || f.sent("provider-1/_test") != 1 {
				t.Fatalf("the retry sent again: %q %v", output, err)
			}
		})
	}
}

func TestNoReplySenderSendsNothingWithoutItsRecord(t *testing.T) {
	for _, tc := range []struct{ nonce, mode string }{
		{"test-2026-12", "unreadable"},
		{"test-2026-12", "ignored"},
		{"test-2026-12", "race"},
		{"Bad Nonce", "ok"},
		{"ends-with-a-", "ok"},
		{strings.Repeat("a", 41), "ok"},
	} {
		t.Run(tc.nonce+"/"+tc.mode, func(t *testing.T) {
			f := newNoReplyFixture(t)
			if output, err := f.run(tc.nonce, tc.mode); err == nil || f.sent("provider-1/_test") != 0 {
				t.Fatalf("sent without a record: %q %v", output, err)
			}
		})
	}
}

// An evicted speculative deploy leaves B behind; its heal brings A back.
func TestNoReplySenderKeepsARecordOfEveryNonce(t *testing.T) {
	f := newNoReplyFixture(t)
	for _, nonce := range []string{"test-nonce-a", "test-nonce-b", "test-nonce-a", "test-nonce-b"} {
		if output, err := f.run(nonce, "ok"); err != nil {
			t.Fatalf("%s: %q %v", nonce, output, err)
		}
	}
	if got := f.sent("provider-1/_test"); got != 2 {
		t.Fatalf("two values sent %d mails", got)
	}
}

func TestNoReplySenderIsWiredInAndRunsLast(t *testing.T) {
	doc := manifest(t, "k8s/providers/hetzner/apps/customer-identity/cron-job-setup.yaml")
	containers, ok := field(t, doc, "spec", "jobTemplate", "spec", "template", "spec", "containers").([]any)
	if !ok || len(containers) != 1 {
		t.Fatal("expected the setup container")
	}
	container, ok := containers[0].(map[string]any)
	if !ok {
		t.Fatal("setup container is not a mapping")
	}
	command, ok := container["command"].([]any)
	if !ok || len(command) == 0 {
		t.Fatal("missing setup command")
	}
	script, ok := command[len(command)-1].(string)
	if !ok {
		t.Fatal("the setup script must be a string")
	}
	parts := regexp.MustCompile(`(?m)^test_no_reply_sender$`).Split(script, -1)
	if len(parts) != 2 {
		t.Fatalf("expected one unconditional call, found %d", len(parts)-1)
	}
	// Only the summary may follow, so nothing can fail or write after the mail.
	const summary = `^\s*summary="[^"\n]*"\nif \(\(\$\{#changes\[@\]\}\)\); then\n  log [^\n]*\nelse\n  log [^\n]*\nfi\s*$`
	if !regexp.MustCompile(summary).MatchString(parts[1]) {
		t.Fatalf("the sender test must run last; after it: %s", parts[1])
	}
	env, ok := container["env"].([]any)
	if !ok {
		t.Fatal("missing setup environment")
	}
	for _, entry := range env {
		variable, ok := entry.(map[string]any)
		if !ok || variable["name"] != "NO_REPLY_TEST_NONCE" {
			continue
		}
		nonce, ok := variable["value"].(string)
		if !ok || nonce == "" {
			t.Fatal("a declared nonce must be a literal value")
		}
		f := newNoReplyFixture(t)
		if output, err := f.run(nonce, "ok"); err != nil || f.sent("provider-1/_test") != 1 {
			t.Fatalf("the declared nonce does not work: %q %v", output, err)
		}
	}
}

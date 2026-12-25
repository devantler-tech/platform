package portaldirectory

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestCustomerMailProviderRollout(t *testing.T) {
	const candidate = `{"id":"202","description":"Customer identity mail relay","state":"EMAIL_PROVIDER_INACTIVE",
		"smtp":{"host":"127.0.0.1:2525","senderAddress":"sender@example.invalid","senderName":"Fixture Sender","none":{}}}`
	active := strings.Replace(candidate, "EMAIL_PROVIDER_INACTIVE", "EMAIL_PROVIDER_ACTIVE", 1)
	wrongAuth := strings.Replace(candidate, `"none":{}`, `"plain":{}`, 1)
	wrongHost := strings.Replace(candidate, "127.0.0.1", "198.51.100.1", 1)
	const shared = `{"id":"101","description":"Shared fixture","smtp":{"host":"legacy.example.invalid:587"}}`
	type scenario struct {
		name        string
		mode        string
		candidates  string
		reported    int
		current     string
		writes      string
		failure     string
		legacyReady bool
		rotated     bool
		updateError bool
		testError   bool
	}
	for _, test := range []scenario{
		{name: "default keeps existing sender", mode: "off", legacyReady: true},
		{name: "stage registers inactive provider", mode: "stage", candidates: shared, reported: 1, legacyReady: true, writes: "POST /admin/v1/email/smtp\n"},
		{name: "repeat staging is idempotent", mode: "stage", candidates: candidate, reported: 1, legacyReady: true},
		{name: "stage rolls back to original sender", mode: "stage", candidates: active, reported: 1, writes: "POST /admin/v1/smtp/101/_activate\n"},
		{name: "stage updates the inactive original sender before rollback", mode: "stage", candidates: active, reported: 1, rotated: true,
			writes: "PUT /admin/v1/email/smtp/101\nrecord credential fingerprint\nPOST /admin/v1/smtp/101/_activate\n"},
		{name: "off updates an already active original sender after rotation", mode: "off", rotated: true, legacyReady: true,
			writes: "PUT /admin/v1/email/smtp/101\nrecord credential fingerprint\n"},
		{name: "preserve the active relay when updating fallback credentials fails", mode: "stage", candidates: active, reported: 1,
			rotated: true, updateError: true, writes: "PUT /admin/v1/email/smtp/101\n", failure: "fallback update rejected"},
		{name: "activate staged provider", mode: "active", candidates: candidate, reported: 1, current: "202", writes: "POST /admin/v1/smtp/202/_test\nPOST /admin/v1/email/202/_activate\n"},
		{name: "keep the existing sender when the relay cannot deliver", mode: "active", candidates: candidate, reported: 1, current: "101", testError: true,
			writes: "POST /admin/v1/smtp/202/_test\n", failure: "relay test refused"},
		{name: "test the active relay on every run", mode: "active", candidates: active, reported: 1, current: "202", writes: "POST /admin/v1/smtp/202/_test\n"},
		{name: "fail when the active relay stops delivering", mode: "active", candidates: active, reported: 1, current: "202", testError: true,
			writes: "POST /admin/v1/smtp/202/_test\n", failure: "relay test refused"},
		{name: "refuse to register from an empty provider list", mode: "active", failure: "complete mail provider list"},
		{name: "register and activate the relay on a rebuilt instance", mode: "active", candidates: shared, reported: 1, current: "202",
			writes: "POST /admin/v1/email/smtp\nPOST /admin/v1/smtp/202/_test\nPOST /admin/v1/email/202/_activate\n"},
		{name: "refuse unexpected credentials", mode: "active", candidates: wrongAuth, reported: 1, failure: "configuration has drifted"},
		{name: "refuse a different destination", mode: "active", candidates: wrongHost, reported: 1, failure: "configuration has drifted"},
		{name: "refuse duplicate configurations", mode: "active", candidates: candidate + "," + active, reported: 2, failure: "more than one mail relay"},
		{name: "refuse a partial provider list", mode: "stage", reported: 1, legacyReady: true, failure: "complete mail provider list"},
		{name: "verify current provider readback", mode: "active", candidates: active, reported: 1, current: "101", writes: "POST /admin/v1/smtp/202/_test\n", failure: "not the active provider"},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "writes")
			if err := os.WriteFile(path, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			legacyState := "SMTP_CONFIG_INACTIVE"
			if test.legacyReady {
				legacyState = "SMTP_CONFIG_ACTIVE"
			}
			registry := fmt.Sprintf(`{"details":{"totalResult":"%d"},"result":[%s]}`, test.reported, test.candidates)
			cmd := exec.CommandContext(t.Context(), "bash", "-s", "--", test.mode, registry, test.current, legacyState, path,
				fmt.Sprint(test.rotated), fmt.Sprint(test.updateError), fmt.Sprint(test.testError))
			cmd.Stdin = strings.NewReader(mailProviderHarness +
				producerFunction(t, "reconcile_shared_smtp") + "\n" +
				producerFunction(t, "reconcile_mail_relay") + "\n" +
				producerFunction(t, "reconcile_mail_provider") + "\nreconcile_mail_provider\n")
			output, err := cmd.CombinedOutput()
			if test.failure == "" && err != nil {
				t.Fatalf("reconciliation failed: %v\n%s", err, output)
			}
			if test.failure != "" && (err == nil || !strings.Contains(string(output), test.failure)) {
				t.Fatalf("expected refusal %q, got %v\n%s", test.failure, err, output)
			}
			writes, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if string(writes) != test.writes {
				t.Fatalf("provider mutations = %q, want %q", writes, test.writes)
			}
		})
	}
}

// A mail problem ends the run, so nothing that sign-in needs may come after it.
func TestCustomerMailRunsLast(t *testing.T) {
	_, rest, found := strings.Cut(producerScript(t), "\nreconcile_mail_provider\n")
	if !found || !strings.HasPrefix(strings.TrimSpace(rest), "summary=") || strings.Contains(rest, "\nreconcile_mail_provider\n") {
		t.Fatal("the setup job must reconcile mail once, directly before its summary")
	}
}

const mailProviderHarness = `set -euo pipefail
mail_relay_mode=$1
registry=$2
observed_provider=$3
legacy_state=$4
writes=$5
rotated=$6
update_error=$7
test_error=$8
changes=()
smtp_sender=sender@example.invalid
smtp_sender_name="Fixture Sender"
smtp_host=legacy.example.invalid:587
smtp_description="Shared fixture"
smtp_dir=/fixture
expected_user=fixture-user
expected_password=fixture-password
fingerprint_annotation=fixture.fingerprint
fail() { printf '%s\n' "$1" >&2; exit 1; }
sleep() { :; }
read_secret() {
  [[ $mail_relay_mode != active ]] || fail "read the shared password while the relay is active"
  case "$1" in
    /fixture/username) printf '%s' "$expected_user" ;;
    /fixture/password) printf '%s' "$expected_password" ;;
    *) fail "unexpected secret $1" ;;
  esac
}
secret_json() {
  local digest
  local recorded_password=$expected_password
  if [[ $rotated == true ]]; then recorded_password=previous-fixture-password; fi
  digest=$(printf '%s\n%s' "$expected_user" "$recorded_password" | sha256sum | cut -d' ' -f1)
  jq -nc --arg digest "$digest" '{metadata:{annotations:{"fixture.fingerprint":$digest}}}'
}
patch_secret() {
  local digest
  digest=$(printf '%s\n%s' "$expected_user" "$expected_password" | sha256sum | cut -d' ' -f1)
  jq -e --arg digest "$digest" '. == {metadata:{annotations:{"fixture.fingerprint":$digest}}}' <<<"$1" >/dev/null ||
    fail "wrong credential fingerprint"
  printf '%s\n' 'record credential fingerprint' >> "$writes"
}
api() {
  case "$1 $2" in
    'POST /admin/v1/smtp/_search')
      jq -nc --arg state "$legacy_state" \
        '{result:[{id:"101",host:"legacy.example.invalid:587",senderAddress:"sender@example.invalid",senderName:"Fixture Sender",
          replyToAddress:"reply@example.invalid",tls:true,user:"fixture-user",state:$state}]}'
      ;;
    'PUT /admin/v1/email/smtp/101')
      printf '%s %s\n' "$1" "$2" >> "$writes"
      jq -e '. == {host:"legacy.example.invalid:587",description:"Shared fixture",senderAddress:"sender@example.invalid",
        senderName:"Fixture Sender",replyToAddress:"reply@example.invalid",tls:true,user:"fixture-user",
        plain:{password:"fixture-password"}}' <<<"$3" >/dev/null || fail "wrong fallback provider payload"
      [[ $update_error != true ]] || fail "fallback update rejected"
      printf '%s\n' '{}'
      ;;
    'POST /admin/v1/email/_search')
      [[ $3 == '{"query":{"limit":100}}' ]] || fail "wrong provider query"
      printf '%s\n' "$registry"
      ;;
    'POST /admin/v1/email/smtp')
      printf '%s %s\n' "$1" "$2" >> "$writes"
      jq -e '. == {host:"127.0.0.1:2525",description:"Customer identity mail relay",
        senderAddress:"sender@example.invalid",senderName:"Fixture Sender",tls:false,none:{}}' <<<"$3" >/dev/null ||
        fail "wrong relay provider payload"
      printf '%s\n' '{"id":"202"}'
      ;;
    'POST /admin/v1/smtp/202/_test')
      printf '%s %s\n' "$1" "$2" >> "$writes"
      [[ $3 == '{"receiverAddress":"success@simulator.amazonses.com"}' ]] || fail "wrong test recipient"
      [[ $test_error != true ]] || fail "relay test refused"
      printf '%s\n' '{}'
      ;;
    'POST /admin/v1/smtp/101/_activate'|'POST /admin/v1/email/202/_activate')
      printf '%s %s\n' "$1" "$2" >> "$writes"
      printf '%s\n' '{}'
      ;;
    'GET /admin/v1/email')
      jq -nc --arg id "$observed_provider" '{config:{id:$id}}'
      ;;
    *) fail "unexpected API operation $1 $2" ;;
  esac
}
`

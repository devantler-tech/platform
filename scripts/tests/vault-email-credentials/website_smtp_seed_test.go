package emailcredentials_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

func TestWebsiteSMTPConsumersCanReadWithoutReplacingTheRecord(t *testing.T) {
	config, err := os.ReadFile(filepath.Join(repositoryRoot(), "k8s/bases/infrastructure/openbao/config/job.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	const policy = "app-business-site-smtp-readonly"
	const smtpACL = `path "secret/data/apps/business-site/smtp" { capabilities = ["read"] }`
	policyPattern := `(?ms)^ +bao policy write ` + policy + ` - <<'POLICY'\n(.*?)^ +POLICY\n`
	match := regexp.MustCompile(policyPattern).FindStringSubmatch(string(config))
	if len(match) != 2 || !slices.Equal(strings.Fields(match[1]), strings.Fields(smtpACL)) {
		t.Fatal("the business site and identity mail consumers need one exact read-only SMTP record")
	}
	esoRole := regexp.MustCompile(`(?ms)^ +bao write auth/kubernetes/role/external-secrets \\\n(.*?)^ +ttl=1h\n`).FindStringSubmatch(string(config))
	if len(esoRole) != 2 {
		t.Fatal("the shared external-secrets role is missing")
	}
	bound := regexp.MustCompile(`policies=([^\s]+)`).FindStringSubmatch(esoRole[1])
	if len(bound) != 2 || !slices.Contains(strings.Split(bound[1], ","), policy) {
		t.Fatal("the shared external-secrets role must receive the read-only SMTP policy")
	}
	writer := regexp.MustCompile(`(?ms)^ +bao policy write vault-seed-write - <<'POLICY'\n(.*?)^ +POLICY\n`).FindStringSubmatch(string(config))
	if len(writer) != 2 || strings.Contains(writer[1], "/apps/business-site/smtp\"") {
		t.Fatal("the shared seed writer cannot regain access to the restored SMTP record")
	}
}

func TestWebsiteSMTPSeedKeepsRecoveredCredentials(t *testing.T) {
	const readPath = "/v1/secret/data/apps/business-site/smtp"
	const sourcePair = "source-username|source-password"
	const recoveredPair = "recovered-username|recovered-password"
	for _, test := range []struct {
		name          string
		initial       string
		conflict      bool
		incomplete    bool
		unreadable    bool
		wantWrites    int32
		wantReceipt   string
		verify        bool
		refuseSMTP    bool
		wantSMTP      bool
		policyReplies string
	}{
		{name: "retained", initial: recoveredPair, wantReceipt: "WEBSITE_SMTP_SEED=PASS state=RETAINED"},
		{name: "seed", wantWrites: 1, wantReceipt: "WEBSITE_SMTP_SEED=PASS state=CREATED"},
		{name: "restore wins race", conflict: true, wantWrites: 1, wantReceipt: "WEBSITE_SMTP_SEED=PASS state=RETAINED"},
		{name: "partial recovered", initial: "recovered-username|", wantReceipt: "WEBSITE_SMTP_SEED=UNVERIFIED stage=existing-record"},
		{name: "unreadable recovered", unreadable: true, wantReceipt: "WEBSITE_SMTP_SEED=UNVERIFIED stage=existing-record"},
		{name: "partial source", incomplete: true, wantReceipt: "WEBSITE_SMTP_SEED=UNVERIFIED stage=source"},
		{name: "simulator accepts the retained pair", initial: recoveredPair, verify: true, wantSMTP: true, wantReceipt: "WEBSITE_SMTP_VERIFY=PASS state=SIMULATOR_ACCEPTED"},
		{name: "simulator refusal", initial: recoveredPair, verify: true, wantSMTP: true, refuseSMTP: true, wantReceipt: "WEBSITE_SMTP_VERIFY=UNVERIFIED stage=simulator"},
		{name: "verify does not seed a missing record", verify: true, wantReceipt: "WEBSITE_SMTP_VERIFY=UNVERIFIED stage=existing-record"},
		{name: "verify refuses credential configuration injection", initial: "fixture-user|fixture-pass\nverbose", verify: true, wantReceipt: "WEBSITE_SMTP_VERIFY=UNVERIFIED stage=simulator"},
		{name: "policy refuses anonymous and alternative senders", initial: recoveredPair, policyReplies: "250 530 554 554", wantReceipt: "WEBSITE_SMTP_POLICY=PASS anonymous=REFUSED envelope=REFUSED header=REFUSED"},
		{name: "policy reports unexpected alternate envelope acceptance", initial: recoveredPair, policyReplies: "250 530 250", wantReceipt: "WEBSITE_SMTP_POLICY=UNVERIFIED stage=envelope smtp=250 curl_exit=0"},
		{name: "policy distinguishes a disconnect from an identity rejection", initial: recoveredPair, policyReplies: "250 530 000", wantReceipt: "WEBSITE_SMTP_POLICY=UNVERIFIED stage=envelope smtp=000 curl_exit=7"},
		{name: "policy keeps unrecognized SMTP output private", initial: recoveredPair, policyReplies: "250 530 private-response-data", wantReceipt: "WEBSITE_SMTP_POLICY=UNVERIFIED stage=envelope smtp=unavailable curl_exit=55"},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			jwt := filepath.Join(dir, "jwt")
			if err := os.WriteFile(jwt, []byte("synthetic-login-jwt"), 0600); err != nil {
				t.Fatal(err)
			}
			kubectl := filepath.Join(dir, "kubectl")
			sourceUsername, sourcePassword, _ := strings.Cut(sourcePair, "|")
			sourceFields := map[string][]byte{"username": []byte(sourceUsername)}
			if !test.incomplete {
				sourceFields["attribute.ses_smtp_password_v4"] = []byte(sourcePassword)
			}
			source, err := json.Marshal(map[string]map[string][]byte{"data": sourceFields})
			if err != nil {
				t.Fatal(err)
			}
			stub := "#!/bin/sh\n[ \"$*\" = '--context=admin@prod -n aws get secret business-site-smtp-credentials -o json' ] || exit 2\nprintf x > \"$SMTP_TEST_SOURCE_ACCESSED\"\nprintf '%s\\n' '" + string(source) + "'\n"
			if err := os.WriteFile(kubectl, []byte(stub), 0700); err != nil {
				t.Fatal(err)
			}
			realCurl, err := exec.LookPath("curl")
			if err != nil {
				t.Fatal(err)
			}
			curlStub := `#!/bin/bash
set -euo pipefail
for arg in "$@"; do
  if [[ "$arg" == --mail-rcpt ]]; then
    if [[ -n "$SMTP_TEST_POLICY_REPLIES" ]]; then
      [[ "$1" == --disable && "$*" == *" --ssl-reqd "* && "$*" != *" --insecure "* &&
         "$*" != *" --retry "* && "$*" != *"recovered-password"* ]] || exit 90
      sender= kind= url= recipient= message= auth=no
      while (( $# )); do
        case "$1" in
          --url) url=$2; shift ;;
          --mail-from) sender=$2; shift ;;
          --mail-rcpt) recipient=$2; shift ;;
          --upload-file) message=$2; shift ;;
          --write-out) kind=$2; shift ;;
          --config)
            [[ $(cat "$2") == 'user = "recovered-username:recovered-password"' ]] || exit 91
            auth=yes; shift ;;
        esac
        shift
      done
      [[ "$kind" == '%{response_code}' ]] || exit 92
      IFS= read -r header < "$message"
      trace="$SMTP_TEST_DIR/smtp-requests"
      touch "$trace"
      count=$(wc -l < "$trace")
      printf '%s|%s|%s|%s|%s\n' "$url" "$sender" "$recipient" "${header%$'\r'}" "$auth" >> "$trace"
      read -r -a replies <<< "$SMTP_TEST_POLICY_REPLIES"
      printf '%s' "${replies[$count]}"
      case "${replies[$count]}" in
        250) exit 0 ;;
        000) exit 7 ;;
        *) exit 55 ;;
      esac
    fi
    printf '%s\n' "$@" >"$SMTP_TEST_DIR/smtp-args"
    while (( $# )); do
      case "$1" in
        --config) cp -- "$2" "$SMTP_TEST_DIR/smtp-config"; shift ;;
        --upload-file) cp -- "$2" "$SMTP_TEST_DIR/smtp-message"; shift ;;
      esac
      shift
    done
    exit "$SMTP_TEST_CURL_EXIT"
  fi
done
exec "$SMTP_TEST_REAL_CURL" "$@"
`
			if err := os.WriteFile(filepath.Join(dir, "curl"), []byte(curlStub), 0700); err != nil {
				t.Fatal(err)
			}

			var writes atomic.Int32
			var revocations atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v1/auth/kubernetes/login" {
					var login map[string]string
					if r.Method != http.MethodPost || json.NewDecoder(r.Body).Decode(&login) != nil ||
						!reflect.DeepEqual(login, map[string]string{"role": "business-site-smtp-seed", "jwt": "synthetic-login-jwt"}) {
						t.Error("unexpected scoped login request")
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"auth": map[string]string{"client_token": "synthetic-scope-token"}})
					return
				}
				if r.Header.Get("X-Vault-Token") != "synthetic-scope-token" {
					t.Error("request missed the scoped token")
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				switch {
				case r.URL.Path == "/v1/auth/token/revoke-self" && r.Method == http.MethodPost:
					revocations.Add(1)
					w.WriteHeader(http.StatusNoContent)
				case r.URL.Path == readPath && r.Method == http.MethodGet:
					if test.unreadable {
						w.WriteHeader(http.StatusForbidden)
						return
					}
					pair := test.initial
					if test.wantWrites == 1 && writes.Load() > 0 {
						pair = sourcePair
						if test.conflict {
							pair = recoveredPair
						}
					}
					if pair == "" {
						w.WriteHeader(http.StatusNotFound)
						return
					}
					username, password, _ := strings.Cut(pair, "|")
					_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
						"data": map[string]string{"username": username, "password": password}, "metadata": map[string]int{"version": 1},
					}})
				case r.URL.Path == readPath && r.Method == http.MethodPost:
					writes.Add(1)
					var payload struct {
						Data    map[string]string
						Options map[string]int
					}
					if json.NewDecoder(r.Body).Decode(&payload) != nil || !reflect.DeepEqual(payload.Options, map[string]int{"cas": 0}) ||
						!reflect.DeepEqual(payload.Data, map[string]string{"username": sourceUsername, "password": sourcePassword}) {
						t.Error("seed must write both fields with CAS zero")
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					if test.conflict {
						w.WriteHeader(http.StatusForbidden)
					}
				default:
					t.Error("unexpected endpoint")
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()

			sourceAccessed := filepath.Join(dir, "source-accessed")
			args := []string{filepath.Join(repositoryRoot(), "scripts/seed-business-site-smtp.sh")}
			if test.verify {
				args = append(args, "--verify-simulator")
			} else if test.policyReplies != "" {
				args = append(args, "--verify-simulator-policy")
			}
			command := exec.Command("bash", append(args, server.URL, jwt, dir)...)
			curlExit := "0"
			if test.refuseSMTP {
				curlExit = "67"
			}
			command.Env = append(os.Environ(), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"),
				"SMTP_TEST_SOURCE_ACCESSED="+sourceAccessed, "SMTP_TEST_REAL_CURL="+realCurl,
				"SMTP_TEST_DIR="+dir, "SMTP_TEST_CURL_EXIT="+curlExit, "SMTP_TEST_POLICY_REPLIES="+test.policyReplies)
			output, err := command.CombinedOutput()
			wantPass := strings.Contains(test.wantReceipt, "=PASS")
			if (err == nil) != wantPass || strings.TrimSpace(string(output)) != test.wantReceipt {
				t.Fatalf("unexpected receipt: exit %v, output matched %t", err, strings.TrimSpace(string(output)) == test.wantReceipt)
			}
			if writes.Load() != test.wantWrites || revocations.Load() != 1 {
				t.Fatalf("unexpected proof requests: %d writes and %d revocations", writes.Load(), revocations.Load())
			}
			_, err = os.Stat(sourceAccessed)
			needsSource := test.initial == "" && !test.unreadable && !test.verify && test.policyReplies == ""
			if (needsSource && err != nil) || (!needsSource && !errors.Is(err, os.ErrNotExist)) {
				t.Fatal("a retained record must take precedence over the Kubernetes source")
			}
			if test.policyReplies != "" {
				const origin = "smtp://email-smtp.eu-central-1.amazonaws.com:587|"
				const recipient = "|success@simulator.amazonses.com|"
				const allowed = "no-reply@devantler.tech"
				const alternate = "smtp-policy-probe@devantler.tech"
				wantProbe := []string{
					origin + allowed + recipient + "From: " + allowed + "|yes",
					origin + allowed + recipient + "From: " + allowed + "|no",
					origin + alternate + recipient + "From: " + allowed + "|yes",
					origin + allowed + recipient + "From: " + alternate + "|yes",
				}
				got, err := os.ReadFile(filepath.Join(dir, "smtp-requests"))
				if err != nil || strings.TrimSpace(string(got)) != strings.Join(wantProbe[:len(strings.Fields(test.policyReplies))], "\n") {
					t.Fatal("the policy probe must exercise only its fixed sender cases against the simulator")
				}
				return
			}
			argsOutput, err := os.ReadFile(filepath.Join(dir, "smtp-args"))
			if !test.wantSMTP {
				if !errors.Is(err, os.ErrNotExist) {
					t.Fatal("SMTP should not run in this case")
				}
				return
			}
			if err != nil {
				t.Fatal("the simulator request was not observed")
			}
			argv := strings.Split(strings.TrimSpace(string(argsOutput)), "\n")
			for flag, value := range map[string]string{
				"--url": "smtp://email-smtp.eu-central-1.amazonaws.com:587", "--mail-from": "no-reply@devantler.tech",
				"--mail-rcpt": "success@simulator.amazonses.com",
			} {
				if strings.Count(string(argsOutput), flag+"\n"+value+"\n") != 1 {
					t.Fatalf("the simulator request has the wrong %s", flag)
				}
			}
			if argv[0] != "--disable" || !strings.Contains(string(argsOutput), "\n--ssl-reqd\n") ||
				strings.Contains(string(argsOutput), "--retry") || strings.Contains(string(argsOutput), "--insecure") {
				t.Fatal("the simulator request must require TLS and never retransmit the message")
			}
			config, err := os.ReadFile(filepath.Join(dir, "smtp-config"))
			if err != nil || string(config) != "user = \"recovered-username:recovered-password\"\n" ||
				strings.Contains(string(argsOutput), "recovered-password") {
				t.Fatal("the retained pair must travel only in the private curl configuration")
			}
			message, err := os.ReadFile(filepath.Join(dir, "smtp-message"))
			if err != nil || !strings.Contains(string(message), "\r\nTo: success@simulator.amazonses.com\r\n") ||
				strings.Count(string(message), "\r\nTo:") != 1 || strings.Contains(string(message), "recovered-password") {
				t.Fatal("the synthetic message must name only the simulator and contain no credential material")
			}
		})
	}
}

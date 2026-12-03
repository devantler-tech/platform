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
		name        string
		initial     string
		conflict    bool
		incomplete  bool
		unreadable  bool
		wantWrites  int32
		wantReceipt string
	}{
		{name: "retained", initial: recoveredPair, wantReceipt: "WEBSITE_SMTP_SEED=PASS state=RETAINED"},
		{name: "seed", wantWrites: 1, wantReceipt: "WEBSITE_SMTP_SEED=PASS state=CREATED"},
		{name: "restore wins race", conflict: true, wantWrites: 1, wantReceipt: "WEBSITE_SMTP_SEED=PASS state=RETAINED"},
		{name: "partial recovered", initial: "recovered-username|", wantReceipt: "WEBSITE_SMTP_SEED=UNVERIFIED stage=existing-record"},
		{name: "unreadable recovered", unreadable: true, wantReceipt: "WEBSITE_SMTP_SEED=UNVERIFIED stage=existing-record"},
		{name: "partial source", incomplete: true, wantReceipt: "WEBSITE_SMTP_SEED=UNVERIFIED stage=source"},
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
			command := exec.Command("bash", filepath.Join(repositoryRoot(), "scripts/seed-business-site-smtp.sh"), server.URL, jwt, dir)
			command.Env = append(os.Environ(), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"), "SMTP_TEST_SOURCE_ACCESSED="+sourceAccessed)
			output, err := command.CombinedOutput()
			wantPass := strings.Contains(test.wantReceipt, "=PASS")
			if (err == nil) != wantPass || strings.TrimSpace(string(output)) != test.wantReceipt {
				t.Fatalf("unexpected receipt: exit %v, output matched %t", err, strings.TrimSpace(string(output)) == test.wantReceipt)
			}
			if writes.Load() != test.wantWrites || revocations.Load() != 1 {
				t.Fatalf("unexpected proof requests: %d writes and %d revocations", writes.Load(), revocations.Load())
			}
			_, err = os.Stat(sourceAccessed)
			needsSource := test.initial == "" && !test.unreadable
			if (needsSource && err != nil) || (!needsSource && !errors.Is(err, os.ErrNotExist)) {
				t.Fatal("a retained record must take precedence over the Kubernetes source")
			}
		})
	}
}

package emailcredentials_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
)

const bookingProjection = `{"origin":"https://stalwart.platform.devantler.tech","ownedCalendar":"/dav/cal/portal-booking@example.test/booking/","accountId":"booking","principalId":"operator","username":"portal-booking@example.test","password":"app_fictional_secret","accessProofStart":"2026-01-03T10:00:00Z","accessProofEnd":"2026-01-03T10:15:00Z"}`

func bookingProjectionWithPrincipal(principal string) string {
	return strings.Replace(bookingProjection, "/portal-booking@example.test/", "/"+principal+"/", 1)
}

func TestBookingTransferRequiresPinnedRunningImage(t *testing.T) {
	const repository = "ghcr.io/devantler-tech/platform-private-mail-bootstrap-candidate"
	digest := "sha256:" + strings.Repeat("a", 64)
	pin := repository + "@" + digest
	otherImage := repository + "@sha256:" + strings.Repeat("b", 64)
	dir := t.TempDir()
	jwt := filepath.Join(dir, "jwt")
	if err := os.WriteFile(jwt, []byte("fixture-jwt"), 0600); err != nil {
		t.Fatal(err)
	}
	const kubectl = `#!/bin/bash
case "$5 $6" in
  'get statefulset')
    cat <<EOF
{
  "metadata":{"uid":"controller","generation":1},
  "spec":{"replicas":1,"template":{"spec":{
    "containers":[{"name":"private-mail","image":"$BOOKING_TEST_PIN"}],
    "initContainers":[{"name":"configure","image":"$BOOKING_TEST_PIN","command":["--portal-booking-enrollment-dir"]}]
  }}},
  "status":{"observedGeneration":1,"readyReplicas":1,"updatedReplicas":1,
    "currentRevision":"current","updateRevision":"current"}
}
EOF
    ;;
  'get pod')
    cat <<EOF
{
  "metadata":{"uid":"pod","labels":{"app":"private-mail","controller-revision-hash":"current"},
    "ownerReferences":[{"controller":true,"kind":"StatefulSet","name":"private-mail","uid":"controller"}]},
  "spec":{"containers":[{"name":"private-mail","image":"$BOOKING_TEST_POD_IMAGE"}]},
  "status":{
    "conditions":[{"type":"Ready","status":"True"}],
    "initContainerStatuses":[{"name":"configure","state":{"terminated":{"exitCode":0}}}],
    "containerStatuses":[{"name":"private-mail","ready":true,"state":{"running":{}},
      "image":"$BOOKING_TEST_STATUS_IMAGE","imageID":"$BOOKING_TEST_IMAGE_ID","containerID":"containerd://test"}]
  }
}
EOF
    ;;
  'exec private-mail-0')
    printf 'fixture-only diagnostic\n' >&2
    [[ -n "$BOOKING_TEST_STAGING" ]] || exit 1
    /bin/sh -eu -c "${13}" "${14}" "$BOOKING_TEST_STAGING"
    ;;
  *) exit 1 ;;
esac
`
	// Report the service owner and group independently of the test process.
	const stat = `#!/bin/bash
case "$2" in
  '%a:%u:%g') printf '%s\n' "${BOOKING_TEST_DIRECTORY_METADATA:-700:2000:2000}" ;;
  '%a:%u:%h') printf '%s\n' "${BOOKING_TEST_FILE_METADATA:-600:2000:1}" ;;
  *) exit 1 ;;
esac
`
	const head = `#!/bin/bash
if [[ "$BOOKING_TEST_READ_ERROR" == "yes" ]]; then
  printf 'fixture-only read diagnostic\n' >&2
  exit 1
fi
exec /usr/bin/head "$@"
`
	for name, command := range map[string]string{"kubectl": kubectl, "stat": stat, "head": head} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(command), 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("BOOKING_TEST_PIN", pin)
	t.Setenv("BOOKING_TEST_STAGING", "")
	requireRefusal := func(t *testing.T, stage string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "bash", filepath.Join(repositoryRoot(), "scripts/transfer-portal-stalwart-calendar.sh"), "http://127.0.0.1:38200", jwt, dir)
		output, err := cmd.CombinedOutput()
		refusal, ok := err.(*exec.ExitError)
		if !ok || refusal.ExitCode() != 2 || strings.TrimSpace(string(output)) != "PORTAL_STALWART_TRANSFER=UNVERIFIED stage="+stage {
			t.Fatalf("unexpected result before credential transfer: %s (%v)", output, err)
		}
	}
	for _, tc := range []struct{ name, podImage, reportedImage, reportedID, stage string }{
		{"runtime reports config digest in image", pin, digest, pin, "staged-projection"},
		{"runtime reports pullable image ID", pin, digest, "docker-pullable://" + pin, "staged-projection"},
		{"spec pin alone proves no runtime identity", pin, pin, "", "mail-identity"},
		{"bare digest proves no runtime repository", pin, pin, digest, "mail-identity"},
		{"runtime digest differs", pin, pin, otherImage, "mail-identity"},
		{"runtime repository differs", pin, pin, "ghcr.io/example/image@" + digest, "mail-identity"},
		{"pod spec differs", otherImage, pin, pin, "mail-identity"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("BOOKING_TEST_POD_IMAGE", tc.podImage)
			t.Setenv("BOOKING_TEST_STATUS_IMAGE", tc.reportedImage)
			t.Setenv("BOOKING_TEST_IMAGE_ID", tc.reportedID)
			requireRefusal(t, tc.stage)
		})
	}
	t.Setenv("BOOKING_TEST_POD_IMAGE", pin)
	t.Setenv("BOOKING_TEST_STATUS_IMAGE", pin)
	t.Setenv("BOOKING_TEST_IMAGE_ID", pin)
	for _, tc := range []struct {
		name, file, content, stage      string
		directoryMetadata, fileMetadata string
		directory, readError            bool
	}{
		{name: "missing staging directory", stage: "staged-directory"},
		{name: "accept inherited staging group mode", directory: true, directoryMetadata: "2700:2000:2000", file: "verification.json", stage: "staged-size"},
		{name: "refuse directory group access", directory: true, directoryMetadata: "2750:2000:2000", stage: "staged-directory-metadata"},
		{name: "refuse different directory owner", directory: true, directoryMetadata: "2700:2001:2000", stage: "staged-directory-metadata"},
		{name: "refuse inherited mode for a different group", directory: true, directoryMetadata: "2700:2000:2001", stage: "staged-directory-metadata"},
		{name: "enrollment still pending", directory: true, file: "booking-enrollment.pending.json", content: "fixture pending", stage: "staged-pending"},
		{name: "missing verification file", directory: true, stage: "staged-file"},
		{name: "unsafe file metadata", directory: true, file: "verification.json", fileMetadata: "600:2000:2", stage: "staged-file-metadata"},
		{name: "failed verification read", directory: true, file: "verification.json", readError: true, stage: "staged-read"},
		{name: "empty verification file", directory: true, file: "verification.json", stage: "staged-size"},
		{name: "oversized verification file", directory: true, file: "verification.json", content: strings.Repeat("x", 16385), stage: "staged-size"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			staging := filepath.Join(t.TempDir(), "staging")
			t.Setenv("BOOKING_TEST_STAGING", staging)
			t.Setenv("BOOKING_TEST_DIRECTORY_METADATA", tc.directoryMetadata)
			t.Setenv("BOOKING_TEST_FILE_METADATA", tc.fileMetadata)
			t.Setenv("BOOKING_TEST_READ_ERROR", "")
			if tc.readError {
				t.Setenv("BOOKING_TEST_READ_ERROR", "yes")
			}
			if tc.directory {
				if err := os.Mkdir(staging, 0700); err != nil {
					t.Fatal(err)
				}
			}
			if tc.file != "" {
				if err := os.WriteFile(filepath.Join(staging, tc.file), []byte(tc.content), 0600); err != nil {
					t.Fatal(err)
				}
			}
			requireRefusal(t, tc.stage)
		})
	}
}

func TestBookingCredentialSeedRoleIsCreateOnce(t *testing.T) {
	const identity = "portal-stalwart-calendar-seed"
	policy, role := readerPolicyAndRole(t, identity, identity)
	wantPolicy := `
		path "secret/data/apps/business-site/portal-calendar-stalwart" {
			capabilities = ["create", "read"]
		}
		path "auth/token/revoke-self" {
			capabilities = ["update"]
		}
	`
	if !reflect.DeepEqual(strings.Fields(policy), strings.Fields(wantPolicy)) {
		t.Fatal("the enrollment role can access more than its exact record and session")
	}
	wantRole := map[string]any{
		"backend": "kubernetes", "roleName": identity, "audience": "vault",
		"boundServiceAccountNames": []any{identity}, "boundServiceAccountNamespaces": []any{"business-site"},
		"tokenPolicies": []any{identity}, "tokenNoDefaultPolicy": true,
		"tokenTtl": 600, "tokenMaxTtl": 600,
	}
	if !reflect.DeepEqual(role, wantRole) {
		t.Fatal("the enrollment role must use its single workload identity and short-lived policy")
	}
}

func TestBookingCredentialSeed(t *testing.T) {
	for _, tc := range []struct {
		name, existing, competing, input string
		writes                           int32
		pass, loseResponse               bool
	}{
		{name: "create and read back", input: bookingProjection, writes: 1, pass: true},
		{name: "encoded account separators", input: bookingProjectionWithPrincipal("portal%2Dbooking%40example%2Etest"), writes: 1, pass: true},
		{name: "recover after losing the create response", input: bookingProjection, writes: 1, pass: true, loseResponse: true},
		{name: "replay retained", existing: bookingProjection, input: bookingProjection, pass: true},
		{name: "encoded input replays canonical record", existing: bookingProjection, input: bookingProjectionWithPrincipal("portal-booking%40example.test"), pass: true},
		{name: "existing encoded record requires explicit repair", existing: bookingProjectionWithPrincipal("portal-booking%40example.test"), input: bookingProjection},
		{name: "existing different credential", existing: strings.ReplaceAll(bookingProjection, "fictional_secret", "retained_secret"), input: bookingProjection},
		{name: "creation race", competing: strings.ReplaceAll(bookingProjection, "fictional_secret", "other_secret"), input: bookingProjection, writes: 1},
		{name: "refuse unrelated calendar URL", input: strings.ReplaceAll(bookingProjection, "stalwart.platform.devantler.tech", "elsewhere.example.test")},
		{name: "refuse encoded slash in principal", input: bookingProjectionWithPrincipal("portal-booking%40example.test%2F..")},
		{name: "refuse different principal", input: bookingProjectionWithPrincipal("other%40example.test")},
		{name: "refuse newline on app password", input: strings.Replace(bookingProjection, `"app_fictional_secret"`, `"app_fictional_secret\n"`, 1)},
		{name: "refuse newline on account ID", input: strings.Replace(bookingProjection, `"accountId":"booking"`, `"accountId":"booking\n"`, 1)},
		{name: "refuse newline on collection", input: strings.Replace(bookingProjection, `/booking/"`, `/booking/\n"`, 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			jwt, projection := filepath.Join(dir, "jwt"), filepath.Join(dir, "projection.json")
			for path, content := range map[string]string{jwt: "fictional-jwt", projection: tc.input} {
				if err := os.WriteFile(path, []byte(content), 0600); err != nil {
					t.Fatal(err)
				}
			}
			var writes atomic.Int32
			var revoked atomic.Bool
			var stored atomic.Value
			stored.Store(tc.existing)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/v1/auth/kubernetes/login" && r.Method == http.MethodPost:
					var login map[string]string
					if json.NewDecoder(r.Body).Decode(&login) != nil || login["role"] != "portal-stalwart-calendar-seed" || login["jwt"] != "fictional-jwt" {
						t.Error("unexpected enrollment identity")
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					_, _ = w.Write([]byte(`{"auth":{"client_token":"fictional-token"}}`))
				case r.Header.Get("X-Vault-Token") != "fictional-token":
					t.Error("enrollment request is unauthenticated")
					w.WriteHeader(http.StatusUnauthorized)
				case r.URL.Path == "/v1/auth/token/revoke-self" && r.Method == http.MethodPost:
					revoked.Store(true)
					w.WriteHeader(http.StatusNoContent)
				case r.URL.Path == "/v1/secret/data/apps/business-site/portal-calendar-stalwart" && r.Method == http.MethodGet:
					current := stored.Load().(string)
					if current == "" {
						w.WriteHeader(http.StatusNotFound)
						return
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"data": map[string]string{"verification-json": current}}})
				case r.URL.Path == "/v1/secret/data/apps/business-site/portal-calendar-stalwart" && r.Method == http.MethodPost:
					writes.Add(1)
					var request struct {
						Options map[string]int
						Data    map[string]string
					}
					decodeErr := json.NewDecoder(r.Body).Decode(&request)
					cas, explicitCAS := request.Options["cas"]
					if decodeErr != nil || !explicitCAS || len(request.Options) != 1 || cas != 0 ||
						len(request.Data) != 1 || !json.Valid([]byte(request.Data["verification-json"])) {
						t.Error("enrollment must create exactly one versioned projection using CAS zero")
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					if tc.competing != "" {
						stored.Store(tc.competing)
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					stored.Store(request.Data["verification-json"])
					if tc.loseResponse {
						conn, _, err := http.NewResponseController(w).Hijack()
						if err != nil {
							t.Error("could not simulate lost response")
							return
						}
						_ = conn.Close()
						return
					}
					w.WriteHeader(http.StatusNoContent)
				default:
					t.Error("enrollment touched an endpoint outside its scope")
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()
			output, err := exec.Command("bash", filepath.Join(repositoryRoot(), "scripts/seed-portal-stalwart-calendar.sh"), server.URL, jwt, projection, dir).CombinedOutput()
			if (err == nil) != tc.pass || writes.Load() != tc.writes || strings.Contains(string(output), "fictional_secret") {
				t.Fatalf("unexpected result, writes=%d error=%v", writes.Load(), err)
			}
			if (tc.pass || tc.existing != "" || tc.writes > 0) && !revoked.Load() {
				t.Fatal("the enrollment token was not revoked")
			}
			if tc.pass {
				var want, got map[string]any
				if json.Unmarshal([]byte(bookingProjection), &want) != nil ||
					json.Unmarshal([]byte(stored.Load().(string)), &got) != nil || !reflect.DeepEqual(got, want) {
					t.Fatal("the stored projection must use the portal's decoded calendar path")
				}
			}
		})
	}
}

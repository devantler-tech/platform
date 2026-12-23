package emailcredentials_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
)

const syntheticToken = "test-only-root-token"

type apiFixture struct {
	mu                     sync.Mutex
	keys                   map[string]map[string]any
	mutationRequests       int
	denied                 string
	missingKV              bool
	invalidKV              bool
	rotateAfterDestination bool
}

func credentials() map[string]map[string]any {
	keys := map[string]map[string]any{}
	for _, account := range []string{"admin", "maintainer", "agent"} {
		keys["apps/private-mail/"+account] = map[string]any{
			"password": strings.Repeat("A", 48) + account,
			"recovery": map[string]any{"preserve": true},
		}
	}
	return keys
}

func (f *apiFixture) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if r.Method != http.MethodGet {
		f.mutationRequests++
		http.Error(w, `{"errors":["unexpected mutation"]}`, http.StatusMethodNotAllowed)
		return
	}
	if r.Header.Get("X-Vault-Token") != syntheticToken {
		http.Error(w, `{"errors":["authentication refused"]}`, http.StatusForbidden)
		return
	}
	if r.URL.Path == "/v1/sys/mounts" {
		mounts := map[string]any{}
		if !f.missingKV {
			version := "2"
			if f.invalidKV {
				version = "1"
			}
			mounts["secret/"] = map[string]any{"type": "kv", "options": map[string]string{"version": version}}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": mounts})
		return
	}
	key, ok := strings.CutPrefix(r.URL.Path, "/v1/secret/data/")
	if !ok || !allowedKey(key) {
		http.Error(w, `{"errors":["unexpected path"]}`, http.StatusBadRequest)
		return
	}
	if key == f.denied {
		http.Error(w, `{"errors":["read refused"]}`, http.StatusForbidden)
		return
	}
	if f.rotateAfterDestination && key == "infrastructure/email/admin" {
		f.keys["apps/private-mail/admin"]["password"] = strings.Repeat("B", 48)
	}
	data, exists := f.keys[key]
	if !exists {
		http.Error(w, `{"errors":[]}`, http.StatusNotFound)
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
		"data": data, "metadata": map[string]any{"version": 1},
	}})
}

// allowedKey rejects fixture requests outside the six declared custody paths.
func allowedKey(key string) bool {
	for _, prefix := range []string{"apps/private-mail/", "infrastructure/email/"} {
		for _, account := range []string{"admin", "maintainer", "agent"} {
			if key == prefix+account {
				return true
			}
		}
	}
	return false
}

// repositoryRoot binds fixtures to this test's checkout rather than the caller's directory.
func repositoryRoot() string {
	_, file, _, _ := runtime.Caller(0)
	return filepath.Clean(filepath.Join(filepath.Dir(file), "../../.."))
}

func runMigration(t *testing.T, fixture *apiFixture, mode string) (string, error) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(fixture.serve))
	defer server.Close()
	out, err := runMigrationAt(t, server.URL, mode)
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	if fixture.mutationRequests != 0 {
		t.Errorf("custody verification attempted %d mutations", fixture.mutationRequests)
	}
	return out, err
}

// runMigrationAt confines inputs and checks output privacy and scratch cleanup.
func runMigrationAt(t *testing.T, serverURL, mode string) (string, error) {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	tokenFile := filepath.Join(dir, "token")
	if err := os.WriteFile(tokenFile, []byte(syntheticToken), 0o600); err != nil {
		t.Fatal(err)
	}
	command := exec.Command("bash", "-eu", filepath.Join(repositoryRoot(), "scripts/prepare-email-credentials.sh"))
	command.Env = []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + dir, "LC_ALL=C",
		"BAO_ADDR=" + serverURL, "EMAIL_CUSTODY_MODE=" + mode,
		"EMAIL_CUSTODY_TOKEN_FILE=" + tokenFile,
		"EMAIL_CUSTODY_WORK_DIR=" + dir,
	}
	out, runErr := command.CombinedOutput()
	if strings.Contains(string(out), syntheticToken) || strings.Contains(string(out), strings.Repeat("A", 48)) || strings.Contains(string(out), serverURL) {
		t.Fatal("credential preparation emitted private material")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "token" {
		t.Fatal("credential scratch material survived the operation")
	}
	return string(out), runErr
}

func TestPlanReportsPendingAndMatchingDestinations(t *testing.T) {
	fixture := &apiFixture{keys: credentials()}
	out, err := runMigration(t, fixture, "plan")
	if err != nil || strings.TrimSpace(out) != "EMAIL_CUSTODY_PREPARATION=PLANNED mode=plan existing=0 copied=0 pending=3 unseeded=0" {
		t.Fatalf("plan must report three pending destinations: %v %s", err, out)
	}

	for key, data := range credentials() {
		destination := strings.Replace(key, "apps/private-mail/", "infrastructure/email/", 1)
		fixture.keys[destination] = data
	}
	out, err = runMigration(t, fixture, "plan")
	if err != nil || strings.TrimSpace(out) != "EMAIL_CUSTODY_PREPARATION=PLANNED mode=plan existing=3 copied=0 pending=0 unseeded=0" {
		t.Fatalf("plan must report three matching destinations: %v %s", err, out)
	}
}

func TestPlanRefusesConflictsAndUnreadableState(t *testing.T) {
	for _, name := range []string{
		"destination-conflict", "destination-extra-field", "destination-without-source",
		"read-refused", "invalid-password", "numeric-field", "invalid-mount",
		"source-rotation", "retired-copy-mode", "invalid-mode",
	} {
		t.Run(name, func(t *testing.T) {
			fixture := &apiFixture{keys: credentials()}
			mode := "plan"
			switch name {
			case "destination-conflict":
				fixture.keys["infrastructure/email/admin"] = map[string]any{"password": strings.Repeat("Z", 48)}
			case "destination-extra-field":
				destination := credentials()["apps/private-mail/admin"]
				destination["recovery"] = map[string]any{"preserve": false}
				fixture.keys["infrastructure/email/admin"] = destination
			case "destination-without-source":
				fixture.keys["infrastructure/email/admin"] = fixture.keys["apps/private-mail/admin"]
				delete(fixture.keys, "apps/private-mail/admin")
			case "read-refused":
				fixture.denied = "apps/private-mail/admin"
			case "invalid-password":
				fixture.keys["apps/private-mail/admin"]["password"] = "invalid"
			case "numeric-field":
				fixture.keys["apps/private-mail/admin"]["extra"] = json.Number("9007199254740993")
			case "invalid-mount":
				fixture.invalidKV = true
			case "source-rotation":
				fixture.rotateAfterDestination = true
			case "retired-copy-mode":
				mode = "copy"
			case "invalid-mode":
				mode = "replace"
			}
			out, err := runMigration(t, fixture, mode)
			if err == nil || !strings.Contains(out, "EMAIL_CUSTODY_PREPARATION=FAIL") {
				t.Fatalf("uncertain state must fail closed: %s", out)
			}
		})
	}
}

func TestUnseededInstallationIsExplicitAndNeverCreatesCredentials(t *testing.T) {
	for _, missingMount := range []bool{false, true} {
		t.Run(fmt.Sprint(missingMount), func(t *testing.T) {
			fixture := &apiFixture{keys: map[string]map[string]any{}, missingKV: missingMount}
			out, err := runMigration(t, fixture, "plan")
			if err != nil || !strings.Contains(out, "=UNSEEDED") || !strings.Contains(out, "unseeded=3") {
				t.Fatalf("fresh installation must report unseeded state: %v %s", err, out)
			}
		})
	}
}

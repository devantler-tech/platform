package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func TestBookkeeperSandboxEnrollmentReplay(t *testing.T) {
	const account = "sf3"
	for _, tc := range []struct {
		name        string
		existing    bool
		lostReply   bool
		delayedRead bool
		legacyMode  bool
		wantWrites  int32
		wantReplay  bool
	}{
		{name: "verified receipt is retained", wantWrites: 1, wantReplay: true},
		{name: "readback resumes the issued credential", delayedRead: true, wantWrites: 1, wantReplay: true},
		{name: "owner-only verified receipt is published on replay", legacyMode: true, wantWrites: 1, wantReplay: true},
		{name: "unrelated existing credential is retained", existing: true},
		{name: "lost one-time reply stops issuance", lostReply: true, wantWrites: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "bookkeeper-sandbox-enrollment")
			path := filepath.Join(dir, bookkeeperEnrollmentFile)
			var writes atomic.Int32
			var replay atomic.Bool
			var mu sync.Mutex
			var description string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				var request struct {
					MethodCalls [][]json.RawMessage `json:"methodCalls"`
				}
				if r.URL.Path != "/jmap" || json.NewDecoder(r.Body).Decode(&request) != nil ||
					len(request.MethodCalls) != 1 || len(request.MethodCalls[0]) != 3 {
					t.Error("unexpected enrollment request")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				var method, tag string
				var args map[string]any
				call := request.MethodCalls[0]
				if json.Unmarshal(call[0], &method) != nil || json.Unmarshal(call[1], &args) != nil ||
					json.Unmarshal(call[2], &tag) != nil || args["accountId"] != account {
					t.Error("enrollment did not stay on the sandbox account")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				result := map[string]any{"accountId": account}
				switch method {
				case "x:AppPassword/get":
					list := []map[string]string{}
					switch {
					case tc.existing:
						list = append(list, map[string]string{"id": "off2", "description": "Existing application"})
					case writes.Load() != 0 && (!tc.delayedRead || replay.Load()):
						list = append(list, map[string]string{"id": "ap2", "description": description})
					}
					result["list"], result["notFound"] = list, []string{}
				case "x:AppPassword/set":
					create, _ := args["create"].(map[string]any)
					credential, _ := create["bookkeeper"].(map[string]any)
					permission, _ := credential["permissions"].(map[string]any)
					description, _ = credential["description"].(string)
					if token, ok := strings.CutPrefix(description, bookkeeperCredentialDescription+" "); !ok || !enrollmentAttemptToken.MatchString(token) || permission["@type"] != "Inherit" || len(args) != 2 || len(create) != 1 {
						t.Error("issuance was not bound to one managed sandbox credential")
					}
					writes.Add(1)
					if tc.lostReply {
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					}
					result["created"] = map[string]map[string]string{
						"bookkeeper": {"id": "ap2", "secret": "app_synthetic_receipt"},
					}
				default:
					t.Error("unexpected enrollment method")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"methodResponses": [][]any{{method, result, tag}}})
			}))
			defer server.Close()
			m := management{client: server.Client(), url: server.URL}
			enroll := func() error {
				return m.enrollBookkeeperSandbox(t.Context(), dir, "stalwart.example.test", "example.test", account)
			}
			if (enroll() == nil) != (tc.wantReplay && !tc.delayedRead) {
				t.Fatal("the initial enrollment returned the wrong verification result")
			}
			info, err := os.Lstat(dir)
			if err != nil || !info.IsDir() || info.Mode().Perm() != 0700 {
				t.Fatal("enrollment did not create the private staging directory")
			}
			if !tc.existing {
				initialMode := os.FileMode(0600)
				if tc.wantReplay && !tc.delayedRead {
					initialMode = 0640
				}
				info, err := os.Lstat(path)
				if err != nil || info.Mode().Perm() != initialMode {
					t.Fatal("receipt permissions do not match its verification state")
				}
			}
			if tc.legacyMode {
				if err := os.Chmod(path, 0600); err != nil {
					t.Fatal(err)
				}
			}
			before, _ := os.ReadFile(path)
			replay.Store(true)
			if (enroll() == nil) != tc.wantReplay || writes.Load() != tc.wantWrites {
				t.Fatalf("replay did not preserve the expected issuance count, got %d", writes.Load())
			}
			after, err := os.ReadFile(path)
			if tc.existing {
				if !os.IsNotExist(err) {
					t.Fatal("a pre-existing credential caused a new enrollment record")
				}
				return
			}
			var receipt bookkeeperEnrollmentReceipt
			if err != nil || json.Unmarshal(after, &receipt) != nil || receipt.Verified != tc.wantReplay {
				t.Fatal("the private receipt did not record the correct verification state")
			}
			wantMode := os.FileMode(0600)
			if receipt.Verified {
				wantMode = 0640
			}
			info, err = os.Lstat(path)
			if err != nil || info.Mode().Perm() != wantMode {
				t.Fatal("replay did not preserve the expected receipt permissions")
			}
			if tc.wantReplay && (receipt.Username != "bookkeeper-sandbox@example.test" || receipt.AccountID != account ||
				receipt.Origin != "https://stalwart.example.test" || receipt.Password != "app_synthetic_receipt") {
				t.Fatal("the receipt was not bound to the exact sandbox credential")
			}
			if !tc.delayedRead && !bytes.Equal(before, after) {
				t.Fatal("replay changed the private enrollment record")
			}
		})
	}
}

func TestBookkeeperSandboxEnrollmentRefusesUnsafeStaging(t *testing.T) {
	parent := t.TempDir()
	target := filepath.Join(parent, "private")
	if err := os.Mkdir(target, 0700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(parent, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	shared := filepath.Join(parent, "shared")
	if err := os.Mkdir(shared, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(shared, 0755); err != nil {
		t.Fatal(err)
	}
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer server.Close()
	m := management{client: server.Client(), url: server.URL}
	for _, path := range []string{link + "/", shared, filepath.Join(parent, "missing-parent", "enrollment")} {
		if err := m.enrollBookkeeperSandbox(t.Context(), path, "stalwart.example.test", "example.test", "sf3"); err != errConfiguration {
			t.Fatalf("unsafe staging path received %v", err)
		}
	}
	if requests.Load() != 0 {
		t.Fatal("enrollment contacted Stalwart before it secured the staging directory")
	}
	if info, err := os.Lstat(shared); err != nil || info.Mode().Perm() != 0755 {
		t.Fatal("enrollment changed permissions on a shared directory")
	}
}

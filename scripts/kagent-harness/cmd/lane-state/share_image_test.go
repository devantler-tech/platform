package main

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// The image build runs this in the finished Codex image, without a network. It
// proves what a run with a copy of the sign-in depends on: Codex works without a
// refresh token, and when the access token is refused it ends the turn and says
// that it cannot renew it.
func TestTheImagesCodexWorksWithACopyOfTheSignIn(t *testing.T) {
	program := os.Getenv("LANE_TEST_PROGRAM")
	if program == "" {
		t.Skip("only in the Codex image")
	}
	stored := lastingSignIn(time.Now().Add(48 * time.Hour))
	copied, err := withoutRefreshToken([]byte(stored))
	if err != nil {
		t.Fatal(err)
	}
	for name, accepted := range map[string]bool{"accepted": true, "refused": false} {
		t.Run(name, func(t *testing.T) {
			var mu sync.Mutex
			var asked, renewals []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				mu.Lock()
				defer mu.Unlock()
				switch {
				case strings.HasSuffix(r.URL.Path, "/renew"):
					renewals = append(renewals, string(body))
					w.WriteHeader(http.StatusUnauthorized)
					_, _ = io.WriteString(w, `{"error":{"code":"invalid_request"}}`)
				case !strings.HasSuffix(r.URL.Path, "/responses"):
					w.WriteHeader(http.StatusNotFound)
				case !accepted:
					asked = append(asked, r.Header.Get("Authorization"))
					w.WriteHeader(http.StatusUnauthorized)
				default:
					asked = append(asked, r.Header.Get("Authorization"))
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = io.WriteString(w, `event: response.created
data: {"type":"response.created","response":{"id":"r"}}

event: response.output_item.done
data: {"type":"response.output_item.done","item":{"type":"message","role":"assistant","id":"m","content":[{"type":"output_text","text":"done"}]}}

event: response.completed
data: {"type":"response.completed","response":{"id":"r","usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}

`)
				}
			}))
			t.Cleanup(server.Close)
			t.Setenv("HOME", t.TempDir())
			t.Setenv("LANE_CODEX_CHECKOUT", t.TempDir())
			t.Setenv("CODEX_REFRESH_TOKEN_URL_OVERRIDE", server.URL+"/renew")
			record := &runRecord{started: time.Now()}
			var stream strings.Builder
			args := []string{program, "app-server", "--strict-config", "--stdio"}
			success, err := imageCodexTurn(t, args, server.URL, "gpt-5", string(copied), &stream, record)
			mu.Lock()
			defer mu.Unlock()
			t.Cleanup(func() {
				if t.Failed() {
					t.Logf("asked %d times, %d renewals, final %q, Codex said:\n%s", len(asked), len(renewals), record.Final, stream.String())
				}
			})
			if len(asked) == 0 || !strings.HasPrefix(asked[0], "Bearer ") || len(asked[0]) < 50 {
				t.Fatal("Codex did not ask the model with the copy's access token")
			}
			if after, err := readPrivate(filepath.Join(os.Getenv("CODEX_HOME"), "auth.json")); err != nil || string(after) != string(copied) {
				t.Errorf("Codex changed the copy (%v)", err)
			}
			if accepted {
				if err != nil || !success || record.Final != "done" || len(renewals) != 0 {
					t.Errorf("the turn did not complete: success=%t, %v", success, err)
				}
				return
			}
			if success {
				t.Error("a refused run reports success")
			}
			if said := fmt.Sprint(stream.String(), err); !strings.Contains(said, "could not be refreshed") {
				t.Error("the run does not say why it ended")
			}
			for _, renewal := range renewals {
				if strings.Contains(renewal, "stored-refresh") {
					t.Error("the run knows the stored refresh token")
				}
			}
		})
	}
}

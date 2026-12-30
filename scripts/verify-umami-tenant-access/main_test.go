package main

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
)

var accessTestWebsites = [...]string{"10000000-0000-4000-8000-000000000001", "10000000-0000-4000-8000-000000000002"}
var accessTestTeams = [...]string{"20000000-0000-4000-8000-000000000001", "20000000-0000-4000-8000-000000000002"}
var accessTestTokens = [...]string{"fictional-umami-tenant-a", "fictional-umami-tenant-b"}

const accessTestResponseMarker = "Private fictional website"
const accessTestUnauthorized = `{"error":{"message":"Unauthorized","code":"unauthorized","status":401}}`

type accessTestProbe struct {
	account, website int
	stats            bool
}

type accessTestOverride struct {
	probe   accessTestProbe
	attempt int
	status  int
	body    string
}

func accessTestWebsite(id, team string) string {
	return fmt.Sprintf(`{"id":%q,"teamId":%q,"name":%q}`, id, team, accessTestResponseMarker)
}

func accessTestServer(t *testing.T, change accessTestOverride) (string, func() []accessTestProbe) {
	t.Helper()
	var mu sync.Mutex
	var calls []accessTestProbe
	attempts := make(map[accessTestProbe]int)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth, bearer := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		account := slices.Index(accessTestTokens[:], auth)
		path, websiteRoute := strings.CutPrefix(r.URL.Path, "/api/websites/")
		id, endpoint, stats := strings.Cut(path, "/")
		website := slices.Index(accessTestWebsites[:], id)
		if r.Method != http.MethodGet || !bearer || account < 0 || !websiteRoute || website < 0 || (stats && endpoint != "stats") {
			t.Error("an unexpected request reached the fixture server")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if stats {
			query := r.URL.Query()
			start, startErr := strconv.ParseInt(query.Get("startAt"), 10, 64)
			end, endErr := strconv.ParseInt(query.Get("endAt"), 10, 64)
			if startErr != nil || endErr != nil || start < 1_000_000_000_000 || end <= start {
				t.Error("stats request did not carry an ordered millisecond window")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
		}

		probe := accessTestProbe{account, website, stats}
		mu.Lock()
		calls = append(calls, probe)
		attempts[probe]++
		attempt := attempts[probe]
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch {
		case change.status != 0 && probe == change.probe && attempt >= change.attempt:
			if change.status == http.StatusFound {
				w.Header().Set("Location", "/redirected")
			}
			w.WriteHeader(change.status)
			_, _ = io.WriteString(w, change.body)
		case account != website:
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, accessTestUnauthorized)
		case stats:
			_, _ = fmt.Fprintf(w, `{"pageviews":%d,"visitors":%d}`, account*2, account)
		default:
			_, _ = io.WriteString(w, accessTestWebsite(id, accessTestTeams[website]))
		}
	}))
	t.Cleanup(server.Close)
	host, port, err := net.SplitHostPort(server.Listener.Addr().String())
	if err != nil || host != "127.0.0.1" {
		t.Fatal("fixture server needs an IPv4 loopback listener")
	}
	return port, func() []accessTestProbe {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(calls)
	}
}

func accessTestArgs(t *testing.T, port string, websites, tokens [2]string) []string {
	t.Helper()
	dir := t.TempDir()
	args := []string{port}
	for i, website := range websites {
		path := filepath.Join(dir, fmt.Sprintf("tenant-%d.token", i))
		if err := os.WriteFile(path, []byte(tokens[i]), 0o600); err != nil {
			t.Fatal(err)
		}
		args = append(args, website, path)
	}
	return args
}

func assertAccessTestPrivate(t *testing.T, text string) {
	t.Helper()
	for _, values := range [][]string{accessTestTokens[:], accessTestWebsites[:], accessTestTeams[:], {accessTestResponseMarker}} {
		for _, value := range values {
			if strings.Contains(text, value) {
				t.Fatal("verifier output exposed fixture authentication or response data")
			}
		}
	}
}

func TestTenantIsolationPassesWithBothReadAndDenialChecks(t *testing.T) {
	port, requests := accessTestServer(t, accessTestOverride{})
	var out bytes.Buffer
	if err := run(t.Context(), accessTestArgs(t, port, accessTestWebsites, accessTestTokens), &out); err != nil {
		t.Fatalf("valid isolation was refused: %v", err)
	}
	assertAccessTestPrivate(t, out.String())
	if line := strings.TrimSpace(out.String()); !strings.Contains(line, "passed") || strings.Contains(line, "\n") {
		t.Fatal("expected one pass line")
	}

	calls := requests()
	for account := range accessTestWebsites {
		foreign := 1 - account
		ownStats := accessTestProbe{account, account, true}
		details := slices.Index(calls, accessTestProbe{account, account, false})
		stats := slices.Index(calls, ownStats)
		foreignDetails := slices.Index(calls, accessTestProbe{account, foreign, false})
		foreignStats := slices.Index(calls, accessTestProbe{account, foreign, true})
		if min(details, stats) < 0 || min(foreignDetails, foreignStats) <= max(details, stats) ||
			!slices.Contains(calls[max(foreignDetails, foreignStats)+1:], ownStats) {
			t.Errorf("account %d lacked own reads before, both foreign checks and an own stats read after", account+1)
		}
	}
}

func TestTenantIsolationFailsClosed(t *testing.T) {
	for name, change := range map[string]accessTestOverride{
		"foreign details visible": {accessTestProbe{0, 1, false}, 1, http.StatusOK, accessTestWebsite(accessTestWebsites[1], accessTestTeams[1])},
		"foreign stats visible":   {accessTestProbe{1, 0, true}, 1, http.StatusOK, `{"pageviews":1,"visitors":1}`},
		"foreign forbidden":       {accessTestProbe{0, 1, true}, 1, http.StatusForbidden, accessTestResponseMarker},
		"foreign server error":    {accessTestProbe{1, 0, false}, 1, http.StatusInternalServerError, accessTestResponseMarker},
		"foreign redirect":        {accessTestProbe{0, 1, true}, 1, http.StatusFound, ""},
		"denial contains stats":   {accessTestProbe{1, 0, true}, 1, http.StatusUnauthorized, strings.TrimSuffix(accessTestUnauthorized, "}") + `,"pageviews":1}`},
		"own incorrect website":   {accessTestProbe{0, 0, false}, 1, http.StatusOK, accessTestWebsite(accessTestWebsites[1], accessTestTeams[0])},
		"own invalid team":        {accessTestProbe{1, 1, false}, 1, http.StatusOK, accessTestWebsite(accessTestWebsites[1], "not-a-uuid")},
		"same team":               {accessTestProbe{1, 1, false}, 1, http.StatusOK, accessTestWebsite(accessTestWebsites[1], accessTestTeams[0])},
		"negative pageviews":      {accessTestProbe{0, 0, true}, 1, http.StatusOK, `{"pageviews":-1,"visitors":1}`},
		"missing visitors":        {accessTestProbe{1, 1, true}, 1, http.StatusOK, `{"pageviews":0}`},
		"expired during checks":   {accessTestProbe{1, 1, true}, 2, http.StatusUnauthorized, accessTestUnauthorized},
	} {
		t.Run(name, func(t *testing.T) {
			port, _ := accessTestServer(t, change)
			var out bytes.Buffer
			err := run(t.Context(), accessTestArgs(t, port, accessTestWebsites, accessTestTokens), &out)
			if err == nil || strings.Contains(out.String(), "passed") {
				t.Fatal("verification passed on a failing server response")
			}
			assertAccessTestPrivate(t, out.String()+err.Error())
		})
	}
}

func TestTenantIsolationRejectsInvalidInputs(t *testing.T) {
	for name, edit := range map[string]func(*[2]string, *[2]string){
		"same website":    func(websites, _ *[2]string) { websites[1] = websites[0] },
		"invalid website": func(websites, _ *[2]string) { websites[0] = "not-a-uuid" },
		"same token":      func(_, tokens *[2]string) { tokens[1] = tokens[0] },
		"empty token":     func(_, tokens *[2]string) { tokens[0] = "" },
	} {
		t.Run(name, func(t *testing.T) {
			port, requests := accessTestServer(t, accessTestOverride{})
			websites, tokens := accessTestWebsites, accessTestTokens
			edit(&websites, &tokens)
			var out bytes.Buffer
			err := run(t.Context(), accessTestArgs(t, port, websites, tokens), &out)
			if err == nil || strings.Contains(out.String(), "passed") {
				t.Fatal("verification passed with invalid inputs")
			}
			if len(requests()) != 0 {
				t.Error("invalid inputs must be rejected before the first probe")
			}
			assertAccessTestPrivate(t, out.String()+err.Error())
		})
	}
}

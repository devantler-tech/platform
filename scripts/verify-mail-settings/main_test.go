package main

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const healthy = `{"metadata":{"name":"imap","generation":2},"status":{"conditions":[` +
	`{"type":"Synced","status":"True","observedGeneration":2},{"type":"Ready","status":"True"}],"atProvider":{}}}`

func check(t *testing.T, status int, body string, want ...string) (string, error) {
	t.Helper()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Method + " " + r.URL.Path; got != "GET "+settingsPath {
			t.Errorf("unexpected request %q", got)
		}

		w.WriteHeader(status)

		if _, err := io.WriteString(w, body); err != nil {
			t.Errorf("write fixture response: %v", err)
		}
	}))
	defer server.Close()

	live, err := read(t.Context(), server.Client(), server.URL)
	if err != nil {
		return "", err
	}

	var output strings.Builder

	err = verify(want, live, &output)

	return output.String(), err
}

func list(items ...string) string {
	return `{"kind":"SettingList","metadata":{},"items":[` + strings.Join(items, ",") + `]}`
}

func TestMatchingSettingsPass(t *testing.T) {
	output, err := check(t, http.StatusOK, list(healthy), "imap")
	if err != nil || output != "All 1 Settings match the mail server.\n" {
		t.Fatalf("got %q, %v", output, err)
	}
}

func TestDifferenceIsReported(t *testing.T) {
	for name, observed := range map[string]string{
		"imap: differs in maxAuthFailures\n": `"atProvider":{"differs":["maxAuthFailures"]}`,
		"imap: waits for a reload\n":         `"atProvider":{"reloadPending":true}`,
	} {
		output, err := check(t, http.StatusOK, list(strings.Replace(healthy, `"atProvider":{}`, observed, 1)), "imap")
		if !errors.Is(err, errDiffers) || output != name {
			t.Errorf("got %q, %v, want %q", output, err, name)
		}
	}
}

// Each of these must fail, and never as a plain difference: the check could not
// see the whole answer.
func TestUnknownIsNeverAResult(t *testing.T) {
	differs := strings.Replace(healthy, `"atProvider":{}`, `"atProvider":{"differs":["x"]}`, 1)

	for name, test := range map[string]struct {
		status int
		body   string
		want   []string
	}{
		"forbidden":            {http.StatusForbidden, `{}`, []string{"imap"}},
		"not a list":           {http.StatusOK, `{"kind":"Status"}`, []string{"imap"}},
		"another page":         {http.StatusOK, `{"kind":"SettingList","metadata":{"continue":"x"},"items":[` + healthy + `]}`, []string{"imap"}},
		"nothing declared":     {http.StatusOK, list(), nil},
		"missing":              {http.StatusOK, list(), []string{"imap"}},
		"missing beside drift": {http.StatusOK, list(differs), []string{"http", "imap"}},
		"not in Git":           {http.StatusOK, list(healthy), []string{}},
		"never observed":       {http.StatusOK, list(`{"metadata":{"name":"imap","generation":1}}`), []string{"imap"}},
		"observation failed":   {http.StatusOK, list(strings.Replace(healthy, `"Synced","status":"True"`, `"Synced","status":"False"`, 1)), []string{"imap"}},
		"older spec observed":  {http.StatusOK, list(strings.Replace(healthy, `"generation":2`, `"generation":3`, 1)), []string{"imap"}},
	} {
		if _, err := check(t, test.status, test.body, test.want...); err == nil || errors.Is(err, errDiffers) {
			t.Errorf("%s: got %v, want an unknown result", name, err)
		}
	}
}

func TestDeclaredReadsEverySettingInGit(t *testing.T) {
	names, err := declared("../../" + settingsDirectory)
	if err != nil || len(names) < 45 {
		t.Fatalf("got %d names, %v", len(names), err)
	}

	if _, err := declared(t.TempDir()); err == nil {
		t.Fatal("an empty directory passed")
	}
}

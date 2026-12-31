//go:build mattermostintegration

// cspell:ignore mattermostintegration
package main

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The tagged installation fixture needs a disposable Mattermost server and a
// TLS-verified PostgreSQL database on loopback. Only Kubernetes is simulated.
// Never print the fixture's connection or login data.
func TestMattermostInstallation(t *testing.T) {
	var cr installation
	spec, err := os.ReadFile("/spec.json")
	if err != nil || json.Unmarshal(spec, &cr.Spec) != nil || !cr.Spec.ForProvider.valid() ||
		os.Getuid() != 2000 || !strings.Contains(os.Getenv("MM_CONFIG"), "\x40127.0.0.1:5432/mattermost?sslmode=verify-full&sslrootcert=/run/db/ca.crt") {
		t.Fatal("expected rendered configuration in the installation test container")
	}
	cr.Metadata = metadata{UID: "fixture", Generation: 1, ResourceVersion: "1"}
	d := &cr.Spec.ForProvider
	const colleague = "fixture-colleague"
	d.Employees = []string{colleague}
	cm := configMap{Metadata: metadata{ResourceVersion: "2"}, Data: map[string]string{}}
	secrets := map[string]secret{
		credentials: {Metadata: metadata{ResourceVersion: "1"}},
		staff:       {Metadata: metadata{ResourceVersion: "2"}},
	}
	k := api(func(r *http.Request) (int, any) {
		path := r.URL.Path
		if r.Method == "PATCH" && r.Header.Get("Content-Type") != "application/merge-patch+json" {
			t.Fatal("expected merge patch")
		}
		switch path {
		case resource:
			if r.Method == "GET" {
				return 200, cr
			}
		case resource + "/status":
			var change installation
			if r.Method == "PATCH" && json.NewDecoder(r.Body).Decode(&change) == nil {
				if change.Metadata.ResourceVersion != cr.Metadata.ResourceVersion {
					return http.StatusConflict, nil
				}
				cr.Status = change.Status
				cr.Metadata.ResourceVersion += "1"
				return 200, cr
			}
		case config:
			if r.Method == "GET" {
				return 200, cm
			}
			var change struct {
				Metadata metadata
				Data     map[string]*string
			}
			if r.Method == "PATCH" && json.NewDecoder(r.Body).Decode(&change) == nil {
				if change.Metadata.ResourceVersion != cm.Metadata.ResourceVersion {
					return http.StatusConflict, nil
				}
				for name, value := range change.Data {
					if value == nil {
						delete(cm.Data, name)
					} else {
						cm.Data[name] = *value
					}
				}
				cm.Metadata.ResourceVersion += "1"
				return 200, cm
			}
		case credentials, staff:
			if r.Method == "GET" {
				return 200, secrets[path]
			}
			var change secret
			if r.Method == "PATCH" && json.NewDecoder(r.Body).Decode(&change) == nil {
				current := secrets[path]
				if change.Metadata.ResourceVersion != current.Metadata.ResourceVersion {
					return http.StatusConflict, nil
				}
				if current.Data == nil {
					current.Data = map[string][]byte{}
				}
				for name, value := range change.Data {
					current.Data[name] = value
				}
				current.Metadata.ResourceVersion += "1"
				secrets[path] = current
				return 200, current
			}
		}
		t.Fatal("unexpected Kubernetes operation")
		return 500, nil
	})
	ctx := t.Context()
	mm := socket("/var/tmp/mattermost_local.socket")
	public := endpoint{base: "http://127.0.0.1:8065/api/v4", client: &http.Client{Timeout: 3 * time.Second, CheckRedirect: noRedirect}}
	apply := func() connection {
		t.Helper()
		now := time.Now().UTC().Truncate(time.Second)
		if err := k.control(ctx, now); err != nil {
			t.Fatal("plan", err)
		}
		if err := k.actuate(ctx, mm, now); err != nil {
			t.Fatal("local install", err)
		}
		if err := k.control(ctx, now); err != nil {
			t.Fatal("status", err)
		}
		if len(cr.Status.Conditions) != 2 {
			t.Fatal("missing conditions")
		}
		for _, c := range cr.Status.Conditions {
			if c.Status != "True" || c.ObservedGeneration != cr.Metadata.Generation {
				t.Fatal("installation not current")
			}
		}
		var c connection
		if json.Unmarshal(secrets[credentials].Data["connection"], &c) != nil || c.Revision != d.TokenRevision || !id.MatchString(c.Token) {
			t.Fatal("no current connection")
		}
		return c
	}
	stop := startFixture(ctx, t, public)
	first := apply()
	if first != apply() {
		t.Fatal("repeat changed the projection")
	}
	// Native clients sign in by username. Use only the temporary accounts
	// created in the empty test database. Discard the login session.
	signIn := func(name, userID string) {
		t.Helper()
		var account record
		input := map[string]string{"login_id": name, "password": string(secrets[staff].Data[name])}
		if public.call(ctx, "POST", "/users/login", input, &account) != nil || account.ID != userID {
			t.Fatal("could not sign in with the generated onboarding credentials")
		}
	}
	verify := func(c connection, active bool) {
		t.Helper()
		client := public
		client.auth = func() (string, error) { return c.Token, nil }
		var u, staffTeam, internal, news record
		if client.call(ctx, "GET", "/users/me", nil, &u) != nil || u.ID != c.Bridge || u.Roles != "system_user" {
			t.Fatal("bridge identity")
		}
		if client.call(ctx, "GET", "/channels/"+c.Announcements, nil, &news) != nil || news.Type != "P" || news.Team != c.Team || news.Name != "announcements" {
			t.Fatal("announcements unavailable")
		}
		if mm.call(ctx, "GET", "/teams/name/employees", nil, &staffTeam) != nil ||
			mm.call(ctx, "GET", "/teams/"+staffTeam.ID+"/channels/name/internal", nil, &internal) != nil || internal.Type != "P" {
			t.Fatal("missing private staff channel")
		}
		if err := client.call(ctx, "GET", "/channels/"+internal.ID, nil, nil); err != status(403) && err != status(404) {
			t.Fatal("expected an explicit refusal of staff access", err)
		}
		var employee record
		if mm.call(ctx, "GET", "/users/username/"+colleague, nil, &employee) != nil || (employee.Deleted == 0) != active {
			t.Fatal("employee activation")
		}
		if active {
			signIn(d.Owner, c.Owner)
			signIn(colleague, employee.ID)
			var member record
			if mm.call(ctx, "GET", "/channels/"+internal.ID+"/members/"+employee.ID, nil, &member) != nil || member.User != employee.ID {
				t.Fatal("employee missing from Internal")
			}
			if err := mm.call(ctx, "GET", "/teams/"+c.Team+"/members/"+employee.ID, nil, nil); err != status(404) {
				t.Fatal("employee in customer team", err)
			}
		}
	}
	verify(first, true)
	t.Log("fresh install, repeat, owner and employee sign-in, membership and bridge isolation passed")
	stop()
	now := time.Now().UTC().Truncate(time.Second)
	if err := k.actuate(ctx, mm, now); err == nil {
		t.Fatal("installation reported success while Mattermost was stopped")
	}
	if err := k.control(ctx, now); err != nil {
		t.Fatal("could not report the outage", err)
	}
	for _, condition := range cr.Status.Conditions {
		if condition.Status != "False" || condition.ObservedGeneration != cr.Metadata.Generation {
			t.Fatal("the controller kept its readiness through a Mattermost outage")
		}
	}
	stop = startFixture(ctx, t, public)
	if first != apply() {
		t.Fatal("restart changed the projection")
	}
	verify(first, true)
	d.Employees = []string{}
	cr.Metadata.Generation++
	if first != apply() {
		t.Fatal("staff change rotated the bridge")
	}
	verify(first, false)
	d.TokenRevision++
	cr.Metadata.Generation++
	next := apply()
	if next.Token == first.Token || next.TokenID == first.TokenID || next != apply() {
		t.Fatal("rotation did not converge")
	}
	verify(next, false)
	d.Employees = []string{colleague}
	cr.Metadata.Generation++
	if next != apply() {
		t.Fatal("employee reactivation rotated the bridge")
	}
	verify(next, true)
	stop()
	t.Log("outage, restart, employee removal and reactivation, and token revision passed")
}

func startFixture(ctx context.Context, t *testing.T, public endpoint) func() {
	t.Helper()
	cmd := exec.CommandContext(ctx, "/mattermost/bin/mattermost")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	stopped := false
	stop := func() {
		t.Helper()
		if stopped {
			return
		}
		stopped = true
		if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
			t.Error(err)
			return
		}
		select {
		case err := <-done:
			if err != nil {
				t.Error("Mattermost stop", err)
			}
		case <-time.After(15 * time.Second):
			t.Fatal("server shutdown timed out")
		}
	}
	t.Cleanup(stop)
	deadline := time.Now().Add(45 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case err := <-done:
			stopped = true
			t.Fatal("server exited before readiness", err)
		case <-time.After(250 * time.Millisecond):
		}
		if public.call(ctx, "GET", "/system/ping", nil, nil) == nil {
			return stop
		}
	}
	t.Fatal("server readiness timed out")
	return nil
}

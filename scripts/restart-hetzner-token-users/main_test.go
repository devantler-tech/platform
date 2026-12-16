package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
	"time"
)

const tokenUser = `{
  "metadata": {"name": "%s", "generation": 4},
  "spec": {
    "replicas": 2,
    "selector": {"matchLabels": {"app.kubernetes.io/name": "%s", "app.kubernetes.io/instance": "x"}},
    "template": {
      "metadata": {"annotations": {}},
      "spec": {"containers": [{"name": "main", "env": [
        {"name": "OTHER", "value": "x"},
        {"name": "HCLOUD_TOKEN", "valueFrom": {"secretKeyRef": {"name": "hcloud", "key": "token"}}}
      ]}]}
    }
  },
  "status": {"observedGeneration": 4, "replicas": 2, "updatedReplicas": 2, "readyReplicas": 2, "availableReplicas": 2}
}`

type fake struct {
	calls     []string
	documents map[string]string
	// afterRestart replaces a document once its Deployment was restarted.
	afterRestart map[string]string
	restarted    map[string]bool
	logs         string
	fail         string
	// secret is kube-system/hcloud's token; secretAfterRestart replaces it once a
	// restart ran. fluxSecret is flux-system/variables-cluster's hcloud_token.
	secret, secretAfterRestart, fluxSecret string
}

const testToken = "replacement-token"

func (f *fake) call(_ context.Context, args ...string) ([]byte, error) {
	joined := strings.Join(args, " ")
	f.calls = append(f.calls, joined)
	if f.fail != "" && strings.HasPrefix(joined, f.fail) {
		return nil, errors.New("refused")
	}
	switch {
	case args[0] == "rollout" && args[1] == "restart":
		if f.restarted == nil {
			f.restarted = map[string]bool{}
		}
		f.restarted[strings.TrimPrefix(args[2], "deployment/")] = true
	case args[0] == "get" && args[1] == "secret" && args[2] == "variables-cluster":
		return []byte(base64.StdEncoding.EncodeToString([]byte(f.fluxSecret))), nil
	case args[0] == "get" && args[1] == "secret" && args[2] == "hcloud":
		token := f.secret
		if len(f.restarted) > 0 && f.secretAfterRestart != "" {
			token = f.secretAfterRestart
		}
		return []byte(base64.StdEncoding.EncodeToString([]byte(token))), nil
	case args[0] == "get":
		if doc, ok := f.afterRestart[args[2]]; ok && f.restarted[args[2]] {
			return []byte(doc), nil
		}
		doc, ok := f.documents[args[2]]
		if !ok {
			return nil, errors.New("not found")
		}
		return []byte(doc), nil
	case args[0] == "logs":
		return []byte(f.logs), nil
	}
	return nil, nil
}

func healthy() *fake {
	docs := map[string]string{}
	for _, name := range targets {
		docs[name] = strings.ReplaceAll(tokenUser, "%s", name)
	}
	return &fake{documents: docs, secret: testToken, fluxSecret: testToken, logs: "[pod/a/main] started\n[pod/a/main] synced nodes\n"}
}

var afternoon = func() time.Time { return time.Date(2026, 12, 16, 18, 0, 0, 0, time.UTC) }

func noSleep(time.Duration) {}

func TestObserveOnlyReads(t *testing.T) {
	f := healthy()
	var out bytes.Buffer
	if err := run(context.Background(), f.call, &out, "observe", testToken, afternoon, noSleep); err != nil {
		t.Fatal(err)
	}
	logReads := 0
	for _, c := range f.calls {
		switch {
		case strings.HasPrefix(c, "get deployment "),
			c == "get secret hcloud -n kube-system -o jsonpath={.data.token}",
			c == "get secret variables-cluster -n flux-system -o jsonpath={.data.hcloud_token}":
		case strings.HasPrefix(c, "logs "):
			if !strings.HasSuffix(c, " -c main --prefix --tail=-1 --since=1h") {
				t.Fatalf("observe must read the token container's last hour: %s", c)
			}
			logReads++
		default:
			t.Fatalf("observe made a non-read call: %s", c)
		}
	}
	if logReads != 3 {
		t.Fatalf("observe must scan every target's logs, read %d", logReads)
	}
	if !strings.Contains(out.String(), "HETZNER_TOKEN_USERS=OBSERVED") {
		t.Fatalf("missing result line:\n%s", out.String())
	}
}

func TestRestartRollsEachUserInOrderThenChecksLogs(t *testing.T) {
	f := healthy()
	var out bytes.Buffer
	if err := run(context.Background(), f.call, &out, "restart", testToken, afternoon, noSleep); err != nil {
		t.Fatal(err)
	}
	var restarts, statuses, logs []string
	for _, c := range f.calls {
		switch {
		case strings.HasPrefix(c, "rollout restart "):
			restarts = append(restarts, c)
		case strings.HasPrefix(c, "rollout status "):
			if !strings.Contains(c, "--timeout=") {
				t.Fatalf("rollout status without a timeout: %s", c)
			}
			statuses = append(statuses, c)
		case strings.HasPrefix(c, "logs "):
			if !strings.HasSuffix(c, " -c main --prefix --tail=-1 --since-time=2026-12-16T17:59:00Z") ||
				!strings.Contains(c, "app.kubernetes.io/instance=x,app.kubernetes.io/name=") {
				t.Fatalf("logs must read the token container since the restart: %s", c)
			}
			logs = append(logs, c)
		}
	}
	if len(restarts) != 3 || len(statuses) != 3 || len(logs) != 3 {
		t.Fatalf("want 3 restarts, statuses and log reads, got %d/%d/%d", len(restarts), len(statuses), len(logs))
	}
	for i, name := range targets {
		if !strings.Contains(restarts[i], "deployment/"+name+" -n kube-system") {
			t.Fatalf("restart %d is %q, want %s in kube-system", i, restarts[i], name)
		}
	}
	if !strings.Contains(out.String(), "HETZNER_TOKEN_USERS=RESTARTED") {
		t.Fatalf("missing result line:\n%s", out.String())
	}
}

func TestRestartRefusals(t *testing.T) {
	cases := []struct {
		name  string
		edit  func(*fake)
		now   func() time.Time
		stage string
	}{
		{name: "quiet window start", now: func() time.Time { return time.Date(2026, 12, 16, 1, 30, 0, 0, time.UTC) }, stage: "stage=quiet-window"},
		{name: "quiet window end", now: func() time.Time { return time.Date(2026, 12, 16, 5, 44, 0, 0, time.UTC) }, stage: "stage=quiet-window"},
		{name: "missing deployment", edit: func(f *fake) { delete(f.documents, targets[1]) }, stage: "stage=read"},
		{name: "renamed secret", edit: func(f *fake) {
			f.documents[targets[0]] = strings.Replace(f.documents[targets[0]], `"name": "hcloud"`, `"name": "hcloud-old"`, 1)
		}, stage: "stage=identity"},
		{name: "other key", edit: func(f *fake) {
			f.documents[targets[2]] = strings.Replace(f.documents[targets[2]], `"key": "token"`, `"key": "network"`, 1)
		}, stage: "stage=identity"},
		{name: "unsettled before restart", edit: func(f *fake) {
			f.documents[targets[1]] = strings.Replace(f.documents[targets[1]], `"readyReplicas": 2`, `"readyReplicas": 1`, 1)
		}, stage: "stage=precheck"},
		{name: "stale generation", edit: func(f *fake) {
			f.documents[targets[0]] = strings.Replace(f.documents[targets[0]], `"observedGeneration": 4`, `"observedGeneration": 3`, 1)
		}, stage: "stage=precheck"},
		{name: "previous token in cluster", edit: func(f *fake) { f.secret = "previous-token" }, stage: "stage=token"},
		{name: "token changed during restart", edit: func(f *fake) { f.secretAfterRestart = "previous-token" }, stage: "stage=token"},
		{name: "flux copy is the previous token", edit: func(f *fake) { f.fluxSecret = "previous-token" }, stage: "stage=token"},
		{name: "flux copy unreadable", edit: func(f *fake) { f.fail = "get secret variables-cluster" }, stage: "stage=token"},
		{name: "secret unreadable", edit: func(f *fake) { f.fail = "get secret" }, stage: "stage=token"},
		{name: "secret empty", edit: func(f *fake) { f.secret = "" }, stage: "stage=token"},
		{name: "restart refused", edit: func(f *fake) { f.fail = "rollout restart deployment/" + targets[1] }, stage: "stage=restart"},
		{name: "unsettled after restart", edit: func(f *fake) {
			f.afterRestart = map[string]string{targets[1]: strings.Replace(f.documents[targets[1]], `"availableReplicas": 2`, `"availableReplicas": 1`, 1)}
		}, stage: "stage=rollout"},
		{name: "rollout timed out", edit: func(f *fake) { f.fail = "rollout status deployment/" + targets[2] }, stage: "stage=rollout"},
		{name: "authentication failure", edit: func(f *fake) {
			f.logs += "[pod/a/main] hcloud: unable to authenticate (unauthorized)\n"
		}, stage: "stage=auth"},
		{name: "read-only token", edit: func(f *fake) {
			f.logs += "[pod/a/main] route sync: the token is read-only (forbidden, 3f2a)\n"
		}, stage: "stage=auth"},
		{name: "invalid token", edit: func(f *fake) { f.logs += "E1216 error: Invalid Token\n" }, stage: "stage=auth"},
		{name: "empty logs", edit: func(f *fake) { f.logs = " \n" }, stage: "stage=logs"},
		{name: "logs unreadable", edit: func(f *fake) { f.fail = "logs " }, stage: "stage=logs"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := healthy()
			if tc.edit != nil {
				tc.edit(f)
			}
			now := afternoon
			if tc.now != nil {
				now = tc.now
			}
			var out bytes.Buffer
			err := run(context.Background(), f.call, &out, "restart", testToken, now, noSleep)
			if err == nil || !strings.Contains(err.Error(), tc.stage) {
				t.Fatalf("want %s, got %v", tc.stage, err)
			}
			if strings.Contains(out.String(), "HETZNER_TOKEN_USERS=RESTARTED") {
				t.Fatal("reported success after a refusal")
			}
		})
	}
}

func TestPrecheckRefusalRestartsNothing(t *testing.T) {
	f := healthy()
	f.documents[targets[2]] = strings.Replace(f.documents[targets[2]], `"key": "token"`, `"key": "network"`, 1)
	if err := run(context.Background(), f.call, &bytes.Buffer{}, "restart", testToken, afternoon, noSleep); err == nil {
		t.Fatal("expected a refusal")
	}
	for _, c := range f.calls {
		if strings.HasPrefix(c, "rollout ") {
			t.Fatalf("restarted before every target passed its checks: %s", c)
		}
	}
}

func TestQuietWindowBoundaries(t *testing.T) {
	for _, tc := range []struct {
		hour, minute int
		quiet        bool
	}{{1, 29, false}, {1, 30, true}, {3, 0, true}, {5, 44, true}, {5, 45, false}, {18, 0, false}} {
		got := inQuietWindow(time.Date(2026, 12, 16, tc.hour, tc.minute, 0, 0, time.UTC))
		if got != tc.quiet {
			t.Fatalf("%02d:%02d quiet=%v, want %v", tc.hour, tc.minute, got, tc.quiet)
		}
	}
}

func TestUnknownModeIsRefused(t *testing.T) {
	f := healthy()
	if err := run(context.Background(), f.call, &bytes.Buffer{}, "delete", testToken, afternoon, noSleep); err == nil {
		t.Fatal("expected a refusal")
	}
	if len(f.calls) != 0 {
		t.Fatalf("an unknown mode made calls: %v", f.calls)
	}
}

func TestTokenMismatchRestartsNothing(t *testing.T) {
	f := healthy()
	f.secret = "previous-token"
	if err := run(context.Background(), f.call, &bytes.Buffer{}, "restart", testToken, afternoon, noSleep); err == nil {
		t.Fatal("expected a refusal")
	}
	for _, c := range f.calls {
		if strings.HasPrefix(c, "rollout ") {
			t.Fatalf("restarted onto a token that is not HCLOUD_TOKEN: %s", c)
		}
	}
}

func TestMissingExpectedTokenMakesNoCalls(t *testing.T) {
	for _, mode := range []string{"observe", "restart"} {
		f := healthy()
		err := run(context.Background(), f.call, &bytes.Buffer{}, mode, "", afternoon, noSleep)
		if err == nil || !strings.Contains(err.Error(), "stage=token") || len(f.calls) != 0 {
			t.Fatalf("%s without HCLOUD_TOKEN: err=%v calls=%v", mode, err, f.calls)
		}
	}
}

func TestObserveRefusesAnAuthenticationFailure(t *testing.T) {
	f := healthy()
	f.logs += "[pod/b/main] hcloud: unauthorized\n"
	var out bytes.Buffer
	err := run(context.Background(), f.call, &out, "observe", testToken, afternoon, noSleep)
	if err == nil || !strings.Contains(err.Error(), "stage=auth") || strings.Contains(out.String(), "=OBSERVED") {
		t.Fatalf("observe must refuse a logged authentication failure: err=%v\n%s", err, out.String())
	}
}

func TestNoValueIsPrinted(t *testing.T) {
	f := healthy()
	var out bytes.Buffer
	if err := run(context.Background(), f.call, &out, "restart", testToken, afternoon, noSleep); err != nil {
		t.Fatal(err)
	}
	text := out.String()
	for _, edit := range []func(*fake){
		func(f *fake) { f.secret = "previous-token" },
		func(f *fake) { f.fluxSecret = "previous-token" },
	} {
		f2 := healthy()
		edit(f2)
		err := run(context.Background(), f2.call, &out, "restart", testToken, afternoon, noSleep)
		text += out.String() + err.Error()
	}
	for _, v := range []string{testToken, "previous-token", base64.StdEncoding.EncodeToString([]byte(testToken))} {
		if strings.Contains(text, v) {
			t.Fatalf("output contains a token value %q:\n%s", v, text)
		}
	}
}

func TestQuietWindowReachedMidRun(t *testing.T) {
	f := healthy()
	now := func() time.Time {
		if len(f.restarted) > 0 {
			return time.Date(2026, 12, 16, 1, 30, 0, 0, time.UTC)
		}
		return time.Date(2026, 12, 16, 1, 29, 0, 0, time.UTC)
	}
	err := run(context.Background(), f.call, &bytes.Buffer{}, "restart", testToken, now, noSleep)
	if err == nil || !strings.Contains(err.Error(), "stage=quiet-window") || len(f.restarted) != 1 {
		t.Fatalf("want a stop after the first restart once 01:30 is reached: err=%v restarted=%v", err, f.restarted)
	}
}

func TestObserveAcceptsAQuietContainer(t *testing.T) {
	f := healthy()
	f.logs = " \n"
	var out bytes.Buffer
	if err := run(context.Background(), f.call, &out, "observe", testToken, afternoon, noSleep); err != nil {
		t.Fatalf("an hour without log lines is not a failure: %v", err)
	}
}

func TestObserveRefusesAFluxCopyMismatch(t *testing.T) {
	f := healthy()
	f.fluxSecret = "previous-token"
	err := run(context.Background(), f.call, &bytes.Buffer{}, "observe", testToken, afternoon, noSleep)
	if err == nil || !strings.Contains(err.Error(), "flux-system/variables-cluster") {
		t.Fatalf("observe must name the Flux copy that differs: %v", err)
	}
}

func TestAuthFailurePattern(t *testing.T) {
	for _, tc := range []struct {
		line string
		want bool
	}{
		{"hcloud: unable to authenticate your request (unauthorized, 9c1)", true},
		{"the token is read-only (forbidden)", true},
		{"read-only token (token_readonly, 1)", true},
		{"Invalid API token", true},
		{`pods is forbidden: User "system:serviceaccount:kube-system:x" cannot list resource`, false},
		{"synced 3 routes", false},
	} {
		if got := authFailure.MatchString(tc.line); got != tc.want {
			t.Fatalf("%q matched=%v, want %v", tc.line, got, tc.want)
		}
	}
}

type brokenWriter struct{}

func (brokenWriter) Write([]byte) (int, error) { return 0, errors.New("closed") }

func TestLostOutputFailsTheRun(t *testing.T) {
	for _, mode := range []string{"observe", "restart"} {
		err := run(context.Background(), healthy().call, brokenWriter{}, mode, testToken, afternoon, noSleep)
		if err == nil || !strings.Contains(err.Error(), "stage=output") {
			t.Fatalf("%s with a broken output: %v", mode, err)
		}
	}
}

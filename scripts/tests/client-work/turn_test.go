package clientwork_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	work "github.com/devantler-tech/platform/scripts/client-work"
)

const (
	repository = "devantler-tech/fictional-bakery"
	commit     = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	blob       = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	next       = "cccccccccccccccccccccccccccccccccccccccc"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func grant() (work.Lease, work.Approval, work.Installation) {
	now := time.Now()
	l := work.Lease{Item: strings.Repeat("A", 26), Class: "project", Repository: repository,
		Fence: 4, Event: 8, Expires: now.Add(20 * time.Minute), TurnEnds: now.Add(time.Hour)}
	a := work.Approval{Item: l.Item, Class: l.Class, Repository: repository, RepositoryID: 17, Commit: commit}
	return l, a, work.Installation{RepositoryIDs: []int64{17}, FullName: repository,
		Permissions: map[string]string{"contents": "write", "pull_requests": "write", "metadata": "read"},
		Issued:      now, Until: now.Add(time.Hour), Transport: roundTrip(func(*http.Request) (*http.Response, error) {
			panic("admission made a network call")
		})}
}

func TestAdmission(t *testing.T) {
	l, a, g := grant()
	for _, class := range []string{"maintenance", "project", "pace"} {
		l.Class, a.Class = class, class
		if _, err := work.Begin(l, a, g); err != nil {
			t.Fatal(class, err)
		}
	}
	for name, change := range map[string]func(*work.Lease, *work.Approval, *work.Installation){
		"another assignment":      func(l *work.Lease, _ *work.Approval, _ *work.Installation) { l.Item = strings.Repeat("B", 26) },
		"no per-request approval": func(_ *work.Lease, a *work.Approval, _ *work.Installation) { a.Item = "" },
		"other project":           func(l *work.Lease, _ *work.Approval, _ *work.Installation) { l.Repository = "devantler-tech/platform" },
		"other owner": func(l *work.Lease, a *work.Approval, g *work.Installation) {
			l.Repository = "other/bakery"
			a.Repository = l.Repository
			g.FullName = l.Repository
		},
		"wrong id":            func(_ *work.Lease, _ *work.Approval, g *work.Installation) { g.RepositoryIDs[0]++ },
		"renamed":             func(_ *work.Lease, _ *work.Approval, g *work.Installation) { g.FullName = "devantler-tech/other" },
		"shared token":        func(_ *work.Lease, _ *work.Approval, g *work.Installation) { g.RepositoryIDs = []int64{17, 18} },
		"no transport":        func(_ *work.Lease, _ *work.Approval, g *work.Installation) { g.Transport = nil },
		"expired token":       func(_ *work.Lease, _ *work.Approval, g *work.Installation) { g.Until = g.Issued },
		"long token":          func(_ *work.Lease, _ *work.Approval, g *work.Installation) { g.Until = g.Until.Add(time.Second) },
		"workflow permission": func(_ *work.Lease, _ *work.Approval, g *work.Installation) { g.Permissions["workflows"] = "write" },
		"administration":      func(_ *work.Lease, _ *work.Approval, g *work.Installation) { g.Permissions["administration"] = "write" },
		"dead window":         func(l *work.Lease, _ *work.Approval, _ *work.Installation) { l.Expires = time.Now() },
		"long window":         func(l *work.Lease, _ *work.Approval, _ *work.Installation) { l.Expires = l.TurnEnds },
		"long turn": func(l *work.Lease, _ *work.Approval, _ *work.Installation) {
			l.TurnEnds = time.Now().Add(5 * time.Hour)
		},
	} {
		t.Run(name, func(t *testing.T) {
			l, a, g := grant()
			change(&l, &a, &g)
			if _, err := work.Begin(l, a, g); err == nil {
				t.Fatal("admitted")
			}
		})
	}
}

// Run the real SDK against an in-memory installation. No fallback to a network.
// Record every write before replying. An unexpected endpoint fails the test.
type fixture struct {
	t                                        *testing.T
	lease                                    work.Lease
	file, mode, head, tip, state             string
	turn                                     *work.Turn
	read, writes                             []string
	bodies                                   []map[string]any
	keys                                     map[string]bool
	redirected, foreign, promoted, otherBase bool
}

func setup(t *testing.T) *fixture {
	t.Helper()
	l, a, g := grant()
	f := &fixture{t: t, lease: l, file: "site.txt", mode: "100644", state: "open", tip: commit, keys: map[string]bool{}}
	g.Transport = roundTrip(f.reply)
	var err error
	f.turn, err = work.Begin(l, a, g)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *fixture) reply(r *http.Request) (*http.Response, error) {
	const base = "/repos/" + repository + "/"
	if r.URL.Scheme != "https" || r.URL.Host != "api.github.com" || !strings.HasPrefix(r.URL.Path, base) ||
		r.Header.Get("Authorization") != "" {
		f.t.Fatal("wrong origin, repo, or guest authorization")
	}
	route := strings.TrimPrefix(r.URL.RequestURI(), base)
	res := &http.Response{StatusCode: 200, Header: make(http.Header), Request: r}
	text := "{}"
	if r.Method == "GET" {
		f.read = append(f.read, route)
	} else {
		body := map[string]any{}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			f.t.Fatal(err)
		}
		f.writes = append(f.writes, r.Method+" "+route)
		f.bodies = append(f.bodies, body)
		if route == "git/refs" {
			f.head = strings.TrimPrefix(fmt.Sprint(body["ref"]), "refs/heads/")
		}
	}
	switch route {
	case "git/commits/" + commit:
		text = fmt.Sprintf(`{"sha":%q,"tree":{"sha":%q}}`, commit, commit)
		if f.redirected {
			res.StatusCode = 302
			res.Header.Set("Location", "https://api.github.com/repos/devantler-tech/other/git/blobs/"+blob)
		}
	case "git/commits/" + next:
		text = fmt.Sprintf(`{"sha":%q,"tree":{"sha":%q}}`, next, next)
	case "git/trees/" + next + "?recursive=1":
		text = fmt.Sprintf(`{"sha":%q,"truncated":false,"tree":[{"path":"site.txt","mode":"100644","type":"blob","size":3,"sha":%q}]}`, next, blob)
	case "git/trees/" + commit + "?recursive=1":
		text = fmt.Sprintf(`{"sha":%q,"truncated":false,"tree":[
   {"path":%q,"mode":%q,"type":"blob","size":3,"sha":%q,"url":"https://other.invalid"},
   {"path":".github/workflows/test.yml","mode":"100644","type":"blob"}]}`, commit, f.file, f.mode, blob)
	case "git/blobs/" + blob:
		text = "one"
	case "git/refs", "git/ref/heads/" + f.head:
		text = fmt.Sprintf(`{"ref":"refs/heads/%s","object":{"sha":%q}}`, f.head, f.tip)
	case "contents/site.txt":
		f.tip = next
		text = fmt.Sprintf(`{"content":{"sha":%q},"commit":{"sha":%q}}`, next, next)
	case "pulls", "pulls/7":
		text = fmt.Sprintf(`{"number":7,"state":%q,"draft":true,"head":{"ref":%q,"sha":%q,"repo":{"id":17}},"base":{"ref":"main","repo":{"id":17}}}`, f.state, f.head, f.tip)
		if f.foreign {
			text = strings.Replace(text, `"id":17`, `"id":18`, 1)
		}
		if f.promoted {
			text = strings.Replace(text, `"draft":true`, `"draft":false`, 1)
		}
		if f.otherBase {
			text = strings.Replace(text, `"main"`, `"other"`, 1)
		}
	default:
		f.t.Fatalf("unexpected operation %s %s", r.Method, route)
	}
	res.Body = io.NopCloser(strings.NewReader(text))
	return res, nil
}

func (f *fixture) renew(_ context.Context, fence, event int64, key string) (work.Lease, error) {
	if fence != f.lease.Fence || event != f.lease.Event || f.keys[key] || !regexp.MustCompile("^[A-Z2-7]{26}$").MatchString(key) {
		f.t.Fatal("stale fence, event or invalid action key")
	}
	f.keys[key] = true
	f.lease.Fence++
	f.lease.Event++
	return f.lease, nil
}

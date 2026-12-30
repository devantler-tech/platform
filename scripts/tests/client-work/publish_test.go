package clientwork_test

import (
	"context"
	"errors"
	"reflect"
	"regexp"
	"slices"
	"testing"
	"time"

	work "github.com/devantler-tech/platform/scripts/client-work"
)

func ready(t *testing.T) *fixture {
	t.Helper()
	f := setup(t)
	f.checkout()
	if _, err := f.turn.Publish(t.Context(), work.Change{Action: "branch"}, f.renew); err != nil {
		t.Fatal(err)
	}
	return f
}

func TestDraft(t *testing.T) {
	f := ready(t)
	for _, change := range []work.Change{
		{Action: "put", Path: "site.txt", Content: []byte("two")},
		{Action: "open", Title: "Review", Body: "Draft"},
		{Action: "update", Title: "Reviewed", Body: "Revised"},
	} {
		if _, err := f.turn.Publish(t.Context(), change, f.renew); err != nil {
			t.Fatal(change.Action, err)
		}
	}
	if !slices.Equal(f.writes, []string{"POST git/refs", "PUT contents/site.txt", "POST pulls", "PATCH pulls/7"}) ||
		!regexp.MustCompile("^kagent/client-[a-f0-9]{32}$").MatchString(f.head) || len(f.keys) != 4 {
		t.Fatal("unexpected ref, writes or renewal count", f.writes)
	}
	want := []map[string]any{
		{"ref": "refs/heads/" + f.head, "sha": commit},
		{"branch": f.head, "sha": blob, "content": "dHdv", "message": "Update project file for review"},
		{"head": f.head, "base": "main", "title": "Review", "body": "Draft", "draft": true},
		{"title": "Reviewed", "body": "Revised"},
	}
	if !reflect.DeepEqual(f.bodies, want) {
		t.Fatal("unexpected request fields")
	}
	// A new lease on the same item may continue only at its saved draft head.
	l, a, g := grant()
	a.Pull = 7
	g.Transport = roundTrip(f.reply)
	resumed, err := work.Begin(l, a, g)
	if err != nil {
		t.Fatal(err)
	}
	if resumed.Checkout(t.Context(), func(context.Context, string, []byte) error { return nil }) == nil {
		t.Fatal("accepted stale head")
	}
	// Simulate the next freshly approved checkout at the saved PR head.
	a.Commit = next
	resumed, err = work.Begin(l, a, g)
	if err != nil {
		t.Fatal(err)
	}
	f.turn = resumed
	f.checkout()
	if _, err := f.turn.Publish(t.Context(), work.Change{Action: "branch"}, f.renew); err == nil {
		t.Fatal("created a second branch")
	}
}

func TestProhibitedEffects(t *testing.T) {
	put := func(path string) work.Change { return work.Change{Action: "put", Path: path, Content: []byte("two")} }
	for _, action := range []string{"merge", "auto-merge", "approve", "graphql", "workflow", "settings", "tag", "push", "release", "branch", "update", "read-other"} {
		t.Run(action, func(t *testing.T) { refuse(t, ready(t), work.Change{Action: action, Title: "test"}) })
	}
	for _, path := range []string{
		".github/workflows/test.yml", ".GITHUB/actions/test.yml", ".gitmodules", ".git/config", "a/../.github/workflows/x", "/site.txt",
		"other//file", "%2e%2e/other", "site.txt?ref=main", "https://github.com/devantler-tech/other",
	} {
		t.Run(path, func(t *testing.T) { refuse(t, ready(t), put(path)) })
	}
	f := ready(t)
	f.tip = next
	refuse(t, f, put("site.txt"))
	for _, mismatch := range []string{"other head", "closed", "changed commit", "cross-repo", "not draft", "other base"} {
		f = ready(t)
		if _, err := f.turn.Publish(t.Context(), work.Change{Action: "open", Title: "test"}, f.renew); err != nil {
			t.Fatal(err)
		}
		switch mismatch {
		case "cross-repo":
			f.foreign = true
		case "not draft":
			f.promoted = true
		case "other base":
			f.otherBase = true
		case "other head":
			f.head = "other"
		case "closed":
			f.state = "closed"
		case "changed commit":
			f.tip = next
		}
		refuse(t, f, work.Change{Action: "update", Title: "test"})
	}
}

func refuse(t *testing.T, f *fixture, c work.Change) {
	t.Helper()
	before := len(f.writes)
	if _, err := f.turn.Publish(t.Context(), c, f.renew); err == nil || len(f.writes) != before {
		t.Fatal("prohibited effect")
	}
}

func TestRenewal(t *testing.T) {
	for _, bad := range []string{"refused", "same fence", "earlier event", "other item", "other class", "other repo", "expired", "extended turn"} {
		t.Run(bad, func(t *testing.T) {
			f := ready(t)
			change := work.Change{Action: "put", Path: "site.txt", Content: []byte("two")}
			_, err := f.turn.Publish(t.Context(), change, func(ctx context.Context, fence, event int64, key string) (work.Lease, error) {
				l, _ := f.renew(ctx, fence, event, key)
				switch bad {
				case "refused":
					return l, errors.New("stopped")
				case "same fence":
					l.Fence = fence
				case "earlier event":
					l.Event = event - 1
				case "other item":
					l.Item = "BBBBBBBBBBBBBBBBBBBBBBBBBB"
				case "other class":
					l.Class = "pace"
				case "other repo":
					l.Repository = "devantler-tech/platform"
				case "expired":
					l.Expires = time.Now()
				case "extended turn":
					l.TurnEnds = l.TurnEnds.Add(time.Hour)
				}
				return l, nil
			})
			if err == nil || len(f.writes) != 1 || len(f.keys) != 2 {
				t.Fatal("failed renewal reached GitHub or did not run")
			}
			refuse(t, f, change)
		})
	}
}

package main

import (
	"context"
	"strings"
	"testing"
)

func TestMailCheckUsesItsOwnIncident(t *testing.T) {
	api := &fakeGitHub{}
	p := engine(t, t.TempDir(), api)
	mailAt := func(state string, minute int) observation {
		event := eventAt(state, minute)
		event.Route = "mail-drift-check"
		return event
	}

	for _, event := range []observation{
		mailAt("unknown", 0),
		eventAt("firing", 1),
		mailAt("firing", 2),
		mailAt("firing", 3),
		mailAt("unknown", 4),
		mailAt("healthy", 5),
	} {
		if err := p.run(context.Background(), &event); err != nil {
			t.Fatalf("%s %s: %v", event.Route, event.State, err)
		}
	}

	if len(api.issues) != 2 || len(api.comments) != 2 || api.writes != 4 {
		t.Fatalf("unexpected incident counts: %d issues and %d comments", len(api.issues), len(api.comments))
	}
	if !strings.Contains(api.issues[0].Body, "Database health requires investigation") ||
		!strings.Contains(api.issues[1].Body, "Company mail configuration check requires attention") {
		t.Fatal("an observed route was published to the wrong incident")
	}
	for _, comment := range api.comments {
		if comment.Issue != api.issues[1].Number || strings.Contains(comment.Body, "@devantler") {
			t.Fatal("the mail check updated the wrong issue or repeated the mention")
		}
	}
	journal, err := readJournal(p.dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(journal.Pending) != 0 || len(journal.Receipts) != 4 ||
		journal.Routes["cnpg-degraded"].State != "firing" || journal.Routes["mail-drift-check"].State != "healthy" {
		t.Fatal("mail recovery did not retain the independently firing database incident")
	}
}

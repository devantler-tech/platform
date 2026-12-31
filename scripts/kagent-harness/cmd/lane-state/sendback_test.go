package main

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const readyList = `[ "$*" = "--ready --limit 1" ] || exit 64; echo 'board-flow-fields: ready=9 startable=7 growth=1 blocked=2'`

// readyCheckout is a checkout whose ready list does as told.
func readyCheckout(t *testing.T, body string) string {
	t.Helper()
	checkout := t.TempDir()
	scripts := filepath.Join(checkout, ".claude", "scripts")
	if err := os.MkdirAll(scripts, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(scripts, "board-flow-fields.sh"), []byte("#!/bin/sh\n"+body+"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	return checkout
}

func TestARunIsSentBackOnlyWhenItCanGoOn(t *testing.T) {
	previous := readyTime
	readyTime = time.Second
	t.Cleanup(func() { readyTime = previous })
	now := time.Now()
	week := func(used float64) map[string]usageWindow {
		return map[string]usageWindow{"seven_day": {Name: "seven_day", Used: used, Resets: now.Add(84 * time.Hour)}}
	}
	for name, tc := range map[string]struct {
		list    string
		age     time.Duration
		windows map[string]usageWindow
		lead    string
		want    string
	}{
		"work is ready":       {list: readyList, windows: week(10)},
		"limit not known":     {list: readyList},
		"behind its pace":     {list: readyList, windows: week(10), lead: "6h"},
		"nothing ready":       {list: `echo 'board-flow-fields: ready=3 startable=0 growth=0'`, want: "nothing on the Ready list can start"},
		"limit reached":       {list: readyList, windows: week(96), want: "nearly used up"},
		"old limit was reset": {list: readyList, windows: map[string]usageWindow{"five_hour": {Used: 99, Resets: now.Add(-time.Minute)}}},
		"ahead of its pace":   {list: readyList, windows: week(80), lead: "6h", want: "ahead of its pace"},
		"too little time":     {list: readyList, age: sendBackTime + time.Minute, want: "too little of its time"},
		"list fails":          {list: readyList + "; exit 2", want: "could not be read"},
		"list is something":   {list: "echo hello", want: "could not be read"},
		"list never answers":  {list: "sleep 30", want: "could not be read"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(paceLeadVariable, tc.lead)
			record := &runRecord{Session: "s", started: now.Add(-tc.age), limits: usageLimits{windows: tc.windows}}
			b := &sendBack{limit: 3, checkout: readyCheckout(t, tc.list), record: record}
			begun := time.Now()
			reason := b.decide(t.Context(), stopQuestion{Session: "s"}, now)
			if (reason != "") != (tc.want == "") || !strings.Contains(b.why, tc.want) {
				t.Fatalf("told %q, because %q", reason, b.why)
			}
			if reason != "" && !strings.Contains(reason, "can start now: 7.") {
				t.Fatalf("the agent is not told how much is ready: %q", reason)
			}
			if time.Since(begun) > 5*time.Second {
				t.Fatal("the list held up the run")
			}
		})
	}
}

func TestARunIsNotSentBackForever(t *testing.T) {
	b := &sendBack{limit: 3, checkout: readyCheckout(t, readyList), record: &runRecord{Session: "s", started: time.Now()}}
	ask := func() bool { return b.decide(t.Context(), stopQuestion{Session: "s"}, time.Now()) != "" }
	for i := range 3 {
		if !ask() {
			t.Fatalf("not sent back the %d. time: %s", i+1, b.why)
		}
		b.sawCommand("cd x && git push origin HEAD")
	}
	if ask() || !strings.Contains(b.why, "the most") {
		t.Fatalf("sent back more often than the lane allows: %s", b.why)
	}

	b = &sendBack{limit: 3, checkout: b.checkout, record: b.record}
	if !ask() {
		t.Fatal(b.why)
	}
	b.sawCommand("gh pr comment 1 --body x; .claude/scripts/agent-claim.sh claim 1; git status")
	if ask() || !strings.Contains(b.why, "changed nothing") {
		t.Fatalf("sent back again after changing nothing: %s", b.why)
	}
}

func TestOnlyTheRunsOwnEndIsJudged(t *testing.T) {
	b := &sendBack{limit: 3, checkout: readyCheckout(t, readyList), record: &runRecord{Session: "s", started: time.Now()}}
	for name, question := range map[string]stopQuestion{
		"another session": {Session: "other"},
		"no session":      {},
		"helpers running": {Session: "s", Background: []struct{ Status string }{{"running"}}},
	} {
		if b.decide(t.Context(), question, time.Now()) != "" || b.times != 0 {
			t.Errorf("%s: sent back", name)
		}
	}
}

func TestWhatCountsAsAChange(t *testing.T) {
	for command, want := range map[string]bool{
		"git -C work push -u origin HEAD":                          true,
		"gh pr create --draft --title x":                           true,
		"gh pr merge 7 --squash":                                   true,
		"gh issue close 3":                                         true,
		"gh api --method PATCH repos/o/r/issues/1 -f state=closed": true,
		"gh pr view 7 --json title":                                false,
		"gh api repos/o/r/issues/1":                                false,
		"git status; echo push":                                    false,
		"gh issue comment 3 --body done":                           false,
	} {
		b := &sendBack{}
		b.sawClaude([]byte(`{"type":"assistant","message":{"content":[{"type":"tool_use","input":{"command":"` + command + `"}}]}}`))
		if (b.shipped == 1) != want {
			t.Errorf("%q counts %d times", command, b.shipped)
		}
	}
}

func TestTheHookAsksTheRunItBelongsTo(t *testing.T) {
	t.Setenv("LANE_CODEX_CHECKOUT", readyCheckout(t, readyList))
	t.Setenv(sendBackVariable, "2")
	record := &runRecord{Session: "s", started: time.Now()}
	back, closeBack := openSendBack(t.Context(), record)
	name, socket, _ := strings.Cut(back.environment()[0], "=")
	t.Setenv(name, socket)
	ask := func(question string) string {
		var answer strings.Builder
		if err := askStop(strings.NewReader(question), &answer); err != nil {
			t.Fatal(err)
		}
		return answer.String()
	}
	// A long question arrives in pieces, and what follows the object is read too.
	long := `{"session_id":"s","stop_hook_active":false,"background_tasks":[],"last_assistant_message":"` + strings.Repeat("x", 300<<10) + `"}` + strings.Repeat("\n", 5000)
	if got := ask(long); !strings.HasPrefix(got, `{"decision":"block","reason":"Don't end the run yet.`) {
		t.Fatalf("got %q", got)
	}
	for _, question := range []string{`{"session_id":"s"}`, `not JSON`} {
		if got := ask(question); got != "" {
			t.Fatalf("%s: got %q", question, got)
		}
	}
	closeBack()
	if want := "Sent back to work: 1 of at most 2 times; the run ended because it changed nothing since it was last sent back"; len(record.Facts) != 1 || record.Facts[0] != want {
		t.Fatalf("the report says %q", record.Facts)
	}
	if _, err := os.Stat(filepath.Dir(socket)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the socket is left behind")
	}
	if err := askStop(strings.NewReader("{}"), io.Discard); err == nil {
		t.Fatal("a hook without its run is no error")
	}
}

func TestAHookThatIsStillAskingEndsWithTheRun(t *testing.T) {
	t.Setenv("LANE_CODEX_CHECKOUT", readyCheckout(t, "sleep 30"))
	t.Setenv(sendBackVariable, "2")
	back, closeBack := openSendBack(t.Context(), &runRecord{started: time.Now()})
	t.Setenv(stopSocketVariable, back.socket)
	asked := make(chan error, 1)
	go func() { asked <- askStop(strings.NewReader(`{"session_id":"s"}`), io.Discard) }()
	time.Sleep(200 * time.Millisecond)
	begun := time.Now()
	closeBack()
	<-asked
	if time.Since(begun) > 8*time.Second {
		t.Fatal("the hook held up the end of the run")
	}
}

func TestARunWithoutTheSettingIsNeverSentBack(t *testing.T) {
	for setting, facts := range map[string]int{"": 0, "0": 1, "many": 1, "11": 1} {
		t.Setenv(sendBackVariable, setting)
		record := &runRecord{}
		back, closeBack := openSendBack(context.Background(), record)
		closeBack()
		if back != nil || len(back.environment()) != 0 || len(record.Facts) != facts {
			t.Errorf("setting %q: %q", setting, record.Facts)
		}
	}
	t.Setenv(stopSocketVariable, "")
	var answer strings.Builder
	if err := askStop(strings.NewReader("{}"), &answer); err != nil || answer.Len() != 0 {
		t.Fatalf("the hook of such a run said %q, %v", answer.String(), err)
	}
}

// A run that reads the board's limits as a reason to stop has to be told of the exception.
func TestASentBackRunIsToldWhenTheBoardsLimitsLetItStart(t *testing.T) {
	b := &sendBack{limit: 3, checkout: readyCheckout(t, readyList), record: &runRecord{Session: "s", started: time.Now()}}
	reason := b.decide(t.Context(), stopQuestion{Session: "s"}, time.Now())
	for _, want := range []string{"*One more when nothing can move*", "Claims, reviews and the limit on new drafts stay"} {
		if !strings.Contains(reason, want) {
			t.Errorf("the agent is not told %q: %q", want, reason)
		}
	}
	if strings.Contains(reason, "All rules and limits") {
		t.Errorf("the agent can read this as a reason to stop: %q", reason)
	}
}

// A run that finds the list too short fills it instead of ending, also when nothing on it can start.
func TestARunThatFindsTheListTooShortFillsIt(t *testing.T) {
	tell := func(list string) string {
		b := &sendBack{limit: 3, checkout: readyCheckout(t, list), record: &runRecord{Session: "s", started: time.Now()}}
		return b.decide(t.Context(), stopQuestion{Session: "s"}, time.Now())
	}
	for _, count := range []string{"0", "7"} {
		reason := tell("echo 'board-flow-fields: ready=9 startable=" + count + " growth=0'; echo 'continue High x#1'; echo 'refill - startable=" + count + "/12 business=1/3 growth=0/1'")
		for _, want := range []string{"can start now: " + count + ".", "*Keep the list filled*", "business and growth first", "Then claim one of them"} {
			if !strings.Contains(reason, want) {
				t.Errorf("with %s that can start, the agent is not told %q: %q", count, want, reason)
			}
		}
	}
	if reason := tell(readyList); reason == "" || strings.Contains(reason, "refill") {
		t.Errorf("a run with a full list is told to fill it: %q", reason)
	}
}

package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strconv"
	"strings"
	"testing"
	"time"
)

// queued places the fixture's entry at a position in the queue on a main revision.
func queued(position int, main string) string {
	return strings.NewReplacer(
		`"mergeQueueEntry":{`, `"mergeQueueEntry":{"position":`+strconv.Itoa(position)+`,`,
		`"nameWithOwner":`, `"main":{"target":{"oid":"`+main+`"}},"nameWithOwner":`,
	).Replace(validResponse)
}

// departed is GitHub's answer after the pull request left the queue: its entry
// is null, and the synthetic ref can already be deleted.
func departed(t *testing.T, refDeleted bool) string {
	t.Helper()
	before, _, found := strings.Cut(queued(1, baseSHA), `"mergeQueueEntry":{`)
	reply := strings.Replace(before, `"isInMergeQueue":true`, `"isInMergeQueue":false`, 1) + `"mergeQueueEntry":null}}}}`
	if refDeleted {
		reply = strings.Replace(reply, `"ref":{"target":{"oid":"`+groupSHA+`"}}`, `"ref":null`, 1)
	}
	if !found || !json.Valid([]byte(reply)) || strings.Contains(reply, `"isInMergeQueue":true`) ||
		strings.Contains(reply, `"ref":null`) != refDeleted {
		t.Fatalf("broken departed fixture: %s", reply)
	}
	return reply
}

// TestDepartedEntryIsNamed keeps a departed entry apart from an unreadable time (#6465).
func TestDepartedEntryIsNamed(t *testing.T) {
	e, number, err := parseEvent([]byte(validEvent), repository, groupSHA, "merge_group")
	if err != nil {
		t.Fatal(err)
	}
	for _, refDeleted := range []bool{false, true} {
		if _, err := evaluate([]byte(departed(t, refDeleted)), e, number); !errors.Is(err, errNotQueued) {
			t.Fatalf("departed entry (ref deleted: %t) reported: %v", refDeleted, err)
		}
	}
	malformed := strings.Replace(validResponse, "2026-10-14T16:43:58Z", "bad", 1)
	if _, err := evaluate([]byte(malformed), e, number); err == nil || err.Error() != "invalid queue timestamp" {
		t.Fatalf("present entry with a malformed time reported: %v", err)
	}
}

// TestDepartureAroundTheTurn removes the entry just before, in and just after the
// read that gives a run its turn. A waiting run must end at that read. A run that
// already had its turn must be refused by the one read under the production lock.
func TestDepartureAroundTheTurn(t *testing.T) {
	e, number, err := parseEvent([]byte(validEvent), repository, groupSHA, "merge_group")
	if err != nil {
		t.Fatal(err)
	}
	behind, turn := queued(2, sourceSHA), queued(1, baseSHA)
	mainNotReady := queued(1, sourceSHA)
	admitted, err := evaluate([]byte(turn), e, number)
	if err != nil {
		t.Fatal(err)
	}
	const wait, check = time.Millisecond, time.Duration(0)
	for _, refDeleted := range []bool{false, true} {
		gone := departed(t, refDeleted)
		for _, tc := range []struct {
			name     string
			interval time.Duration
			replies  []string
			want     error
		}{
			{"turn comes", wait, []string{behind, mainNotReady, turn}, nil},
			{"leaves behind another entry", wait, []string{behind, gone}, errNotQueued},
			{"leaves first in line before main moved", wait, []string{behind, mainNotReady, gone}, errNotQueued},
			{"leaves before the first read", wait, []string{gone}, errNotQueued},
			{"still queued under the lock", check, []string{turn}, nil},
			{"left between its turn and the lock", check, []string{gone}, errNotQueued},
		} {
			t.Run(tc.name+" (ref deleted: "+strconv.FormatBool(refDeleted)+")", func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				reads := 0
				err := waitForTurn(ctx, func() (witness, error) {
					if reads == len(tc.replies) {
						t.Fatal("queue was read again after a final answer")
					}
					reads++
					return evaluate([]byte(tc.replies[reads-1]), e, number)
				}, admitted.receipt, baseSHA, tc.interval, io.Discard)
				if !errors.Is(err, tc.want) || reads != len(tc.replies) {
					t.Fatalf("got %v after %d reads, want %v after %d", err, reads, tc.want, len(tc.replies))
				}
			})
		}
	}
}

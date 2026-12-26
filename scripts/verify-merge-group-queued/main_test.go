package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const groupSHA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
const baseSHA = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
const sourceSHA = "cccccccccccccccccccccccccccccccccccccccc"
const headRef = "refs/heads/gh-readonly-queue/main/pr-4891-" + baseSHA
const validEvent = `{"action":"checks_requested","repository":{"full_name":"devantler-tech/platform"},"merge_group":{"base_ref":"refs/heads/main","base_sha":"` + baseSHA + `","head_ref":"` + headRef + `","head_sha":"` + groupSHA + `","head_commit":{"id":"` + groupSHA + `","timestamp":"2026-10-14T16:44:00+00:00"}}}`
const validResponse = `{"data":{"repository":{"nameWithOwner":"devantler-tech/platform","ref":{"target":{"oid":"` + groupSHA + `"}},"mergeQueue":{"id":"MQ_actual_queue"},"pullRequest":{"number":4891,"state":"OPEN","baseRefName":"main","headRefOid":"` + sourceSHA + `","isInMergeQueue":true,"mergeQueueEntry":{"id":"MQE_original_entry","enqueuedAt":"2026-10-14T16:43:58Z","headCommit":{"oid":"` + groupSHA + `"},"baseCommit":{"oid":"` + baseSHA + `"},"mergeQueue":{"id":"MQ_actual_queue"},"pullRequest":{"number":4891,"headRefOid":"` + sourceSHA + `"}}}}}}`

// TestSquashQueueWitness accepts the real queue shape without a source parent.
func TestSquashQueueWitness(t *testing.T) {
	e, n, err := parseEvent([]byte(validEvent), repository, groupSHA, "merge_group")
	if err != nil {
		t.Fatal(err)
	}
	got, err := evaluate([]byte(validResponse), e, n)
	if err != nil {
		t.Fatal(err)
	}
	if got.Source != sourceSHA || got.Base != baseSHA || got.Group != groupSHA || got.PR != 4891 {
		t.Fatalf("bad receipt: %+v", got)
	}
	// The ref suffix is the BASE, not the source. No parent/ancestry witness exists
	// for a squash group; only the real queue's exact synthetic revision is used.
	if strings.HasSuffix(got.Ref, got.Source) {
		t.Fatal("fixture must distinguish source and base")
	}
}

// TestEventRefusalsBeforeNetwork rejects unrelated or malformed event identities.
func TestEventRefusalsBeforeNetwork(t *testing.T) {
	for _, tc := range []struct{ name, from, to string }{
		{"eviction action", "checks_requested", "destroyed"},
		{"wrong repository", repository, "someone/platform"},
		{"wrong base", "refs/heads/main", "refs/heads/other"},
		{"wrong group", groupSHA, sourceSHA},
		{"short base", baseSHA, "1234"},
		{"not a queue ref", headRef, "refs/heads/main"},
		{"zero PR", "pr-4891-", "pr-0-"},
		{"PR overflow", "pr-4891-", "pr-999999999999999999999999999999-"},
		{"bad date", "2026-10-14T16:44:00+00:00", "2026-02-30T16:44:00Z"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mutated := strings.ReplaceAll(validEvent, tc.from, tc.to)
			if mutated == validEvent {
				t.Fatal("mutation changed nothing")
			}
			if _, _, err := parseEvent([]byte(mutated), repository, groupSHA, "merge_group"); err == nil {
				t.Fatal("accepted invalid event")
			}
		})
	}
	for _, input := range []string{"", "{", "null", "{}"} {
		if _, _, err := parseEvent([]byte(input), repository, groupSHA, "merge_group"); err == nil {
			t.Fatal("accepted partial event")
		}
	}
	for _, name := range []string{"pull_request", "workflow_dispatch", ""} {
		if _, _, err := parseEvent([]byte(validEvent), repository, groupSHA, name); err == nil {
			t.Fatal("accepted wrong event name")
		}
	}
}

// TestOffsetTimestamps compares instants, not the spelling of UTC offsets.
func TestOffsetTimestamps(t *testing.T) {
	data := strings.ReplaceAll(validEvent, "2026-10-14T16:44:00+00:00", "2026-10-14T18:44:00+02:00")
	e, number, err := parseEvent([]byte(data), repository, groupSHA, "merge_group")
	if err != nil {
		t.Fatal(err)
	}
	for _, enqueued := range []string{"2026-10-14T18:43:58+02:00", "2026-10-14T14:43:58-02:00"} {
		reply := strings.ReplaceAll(validResponse, "2026-10-14T16:43:58Z", enqueued)
		if _, err := evaluate([]byte(reply), e, number); err != nil {
			t.Fatal(err)
		}
	}
	reply := strings.ReplaceAll(validResponse, "2026-10-14T16:43:58Z", "2026-10-14T18:45:00+02:00")
	if _, err := evaluate([]byte(reply), e, number); err == nil {
		t.Fatal("accepted a later replacement entry")
	}
}

// TestQueueRefusals rejects absent, stale and mutually inconsistent API witnesses.
func TestQueueRefusals(t *testing.T) {
	e, number, err := parseEvent([]byte(validEvent), repository, groupSHA, "merge_group")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, from, to string }{
		{"evicted", `"isInMergeQueue":true`, `"isInMergeQueue":false`},
		{"merged", `"state":"OPEN"`, `"state":"MERGED"`},
		{"closed", `"state":"OPEN"`, `"state":"CLOSED"`},
		{"wrong repo", repository, "other/platform"},
		{"wrong PR", `"number":4891`, `"number":4892`},
		{"wrong base ref", `"baseRefName":"main"`, `"baseRefName":"other"`},
		{"wrong group", groupSHA, sourceSHA},
		{"wrong ref only", `"ref":{"target":{"oid":"` + groupSHA + `"}}`, `"ref":{"target":{"oid":"` + sourceSHA + `"}}`},
		{"wrong entry head only", `"headCommit":{"oid":"` + groupSHA + `"}`, `"headCommit":{"oid":"` + sourceSHA + `"}`},
		{"wrong base", baseSHA, sourceSHA},
		{"missing source", sourceSHA, ""},
		{"missing entry", "MQE_original_entry", ""},
		{"other queue", `"mergeQueue":{"id":"MQ_actual_queue"},"pullRequest":{"number":4891,"headRefOid"`, `"mergeQueue":{"id":"MQ_other_queue"},"pullRequest":{"number":4891,"headRefOid"`},
		{"reenqueued", "2026-10-14T16:43:58Z", "2026-10-14T16:45:00Z"},
		{"malformed time", "2026-10-14T16:43:58Z", "bad"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := strings.ReplaceAll(validResponse, tc.from, tc.to)
			if data == validResponse {
				t.Fatal("mutation changed nothing")
			}
			if _, err := evaluate([]byte(data), e, number); err == nil {
				t.Fatal("accepted broken queue witness")
			}
		})
	}
	for _, input := range []string{"", "{", "null", "{}", `{"errors":[{"message":"unreadable"}]}`, strings.Replace(validResponse, `{"data":`, `{"errors":[{"message":"partial failure"}],"data":`, 1)} {
		if _, err := evaluate([]byte(input), e, number); err == nil {
			t.Fatal("accepted missing or errored witness")
		}
	}
}

// This exercises the actual bounded process transport with a native Git
// checkout and a fixture gh executable. No live credentials or APIs are used.
func TestNativeCaptureAndPreflight(t *testing.T) {
	dir := t.TempDir()
	workspace, bin := filepath.Join(dir, "checkout"), filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "GIT_") {
			t.Setenv(strings.SplitN(kv, "=", 2)[0], "")
		}
	}
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	git := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("git", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("fixture git: %v: %s", err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "--quiet", "--initial-branch=main", "--object-format=sha1", workspace)
	for _, message := range []string{"main", "queue"} {
		git("-C", workspace, "-c", "user.name=Queue Fixture", "-c", "user.email=queue@example.invalid", "-c", "commit.gpgsign=false", "commit", "--quiet", "--allow-empty", "-m", message)
	}
	head := git("-C", workspace, "rev-parse", "HEAD")
	parent := git("-C", workspace, "rev-parse", "HEAD^")
	eventPath, responsePath, logPath, output := filepath.Join(dir, "event.json"), filepath.Join(dir, "response.json"), filepath.Join(dir, "calls"), filepath.Join(dir, "output")
	write := func(path, data string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(eventPath, strings.ReplaceAll(validEvent, groupSHA, head))
	// The synthetic ref's suffix and event base are independent of the live
	// target branch. Only the candidate's actual parent controls deployment.
	reply := strings.NewReplacer(groupSHA, head, `"mergeQueueEntry":{`, `"mergeQueueEntry":{"position":1,`, `"nameWithOwner":`, `"main":{"target":{"oid":"`+parent+`"}},"nameWithOwner":`).Replace(validResponse)
	write(responsePath, reply)
	write(output, "")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$QUEUE_TEST_LOG\"\n[ \"$QUEUE_TEST_FAIL\" != 1 ] || exit 1\nif [ -n \"$QUEUE_TEST_FAIL_ONCE\" ] && [ ! -f \"$QUEUE_TEST_FAIL_ONCE\" ]; then printf 'failed\\n' > \"$QUEUE_TEST_FAIL_ONCE\"; exit 1; fi\ncat \"$QUEUE_TEST_RESPONSE\"\n"
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("QUEUE_TEST_LOG", logPath)
	t.Setenv("QUEUE_TEST_RESPONSE", responsePath)
	t.Setenv("GITHUB_EVENT_PATH", eventPath)
	t.Setenv("GITHUB_OUTPUT", output)
	t.Setenv("GITHUB_REPOSITORY", repository)
	t.Setenv("GITHUB_SHA", head)
	t.Setenv("GITHUB_EVENT_NAME", "merge_group")
	t.Setenv("GITHUB_WORKSPACE", workspace)
	t.Setenv("GH_TOKEN", "offline-queue-fixture-not-a-credential")
	t.Setenv("QUEUE_TEST_FAIL", "")
	t.Setenv("QUEUE_TEST_FAIL_ONCE", "")
	var stdout bytes.Buffer
	if err := verify("capture", &stdout); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(output)
	if err != nil {
		t.Fatal(err)
	}
	initial := strings.TrimSpace(strings.TrimPrefix(string(data), "receipt="))
	t.Setenv("QUEUE_RECEIPT", initial)
	if err := verify("check", &stdout); err != nil {
		t.Fatal(err)
	}
	if err := verify("wait", &stdout); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, from, to string }{
		{"position two", `"position":1`, `"position":2`},
		{"missing position", `"position":1,`, ""},
		{"stale parent", `"main":{"target":{"oid":"` + parent + `"}}`, `"main":{"target":{"oid":"` + baseSHA + `"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			write(responsePath, strings.Replace(reply, tc.from, tc.to, 1))
			if err := verify("check", &stdout); err == nil {
				t.Fatal("out-of-order candidate passed the production check")
			}
		})
	}
	log, err := os.ReadFile(logPath)
	if err != nil || !strings.Contains(string(log), "api --hostname github.com graphql") || !strings.Contains(string(log), "-F number=4891") || !strings.Contains(string(log), "-f ref="+headRef) {
		t.Fatalf("wrong native read: %s, %v", log, err)
	}

	for _, tc := range []struct{ name, from, to string }{
		{"new entry", "MQE_original_entry", "MQE_replaced_entry"},
		{"new source", sourceSHA, baseSHA},
		{"evicted", `"isInMergeQueue":true`, `"isInMergeQueue":false`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			write(responsePath, strings.ReplaceAll(reply, tc.from, tc.to))
			before, _ := os.ReadFile(logPath)
			if err := verify("check", &stdout); err == nil {
				t.Fatal("accepted changed receipt")
			}
			after, _ := os.ReadFile(logPath)
			if bytes.Count(after, []byte("\n"))-bytes.Count(before, []byte("\n")) != 1 {
				t.Fatal("evaluation refusal was retried")
			}
		})
	}
	// The real command must name a departed entry, whichever mode reads it.
	write(responsePath, strings.ReplaceAll(departed(t, true), groupSHA, head))
	for _, mode := range []string{"wait", "check"} {
		if err := verify(mode, &stdout); !errors.Is(err, errNotQueued) {
			t.Fatalf("%s reported a departed entry as: %v", mode, err)
		}
	}
	write(responsePath, reply)
	t.Setenv("QUEUE_TEST_FAIL_ONCE", filepath.Join(dir, "one-transport-failure"))
	beforeRetry, _ := os.ReadFile(logPath)
	if err := verify("check", &stdout); err != nil {
		t.Fatalf("transient read did not recover: %v", err)
	}
	afterRetry, _ := os.ReadFile(logPath)
	if bytes.Count(afterRetry, []byte("\n"))-bytes.Count(beforeRetry, []byte("\n")) != 2 {
		t.Fatal("transient control did not make exactly two reads")
	}
	t.Setenv("QUEUE_TEST_FAIL_ONCE", "")
	t.Setenv("QUEUE_TEST_FAIL", "1")
	beforeFailure, _ := os.ReadFile(logPath)
	if err := verify("check", &stdout); err == nil {
		t.Fatal("accepted failed API read")
	}
	afterFailure, _ := os.ReadFile(logPath)
	if bytes.Count(afterFailure, []byte("\n"))-bytes.Count(beforeFailure, []byte("\n")) != 3 {
		t.Fatal("persistent failure escaped the three-read bound")
	}
	t.Setenv("QUEUE_TEST_FAIL", "")
	t.Setenv("QUEUE_RECEIPT", "")
	if err := verify("check", &stdout); err == nil {
		t.Fatal("accepted missing receipt")
	}
	t.Setenv("QUEUE_RECEIPT", initial)
	t.Setenv("GITHUB_SHA", groupSHA)
	if err := verify("check", &stdout); err == nil {
		t.Fatal("accepted mismatched checkout")
	}
	t.Setenv("GITHUB_SHA", head)
	write(filepath.Join(workspace, "dirty"), "untracked")
	if err := verify("check", &stdout); err == nil {
		t.Fatal("accepted dirty checkout")
	}
	// Invalid events must stop before any API read, even when plausible state exists.
	before, _ := os.ReadFile(logPath)
	write(eventPath, `{}`)
	if err := verify("capture", &stdout); err == nil {
		t.Fatal("accepted malformed event")
	}
	after, _ := os.ReadFile(logPath)
	if !bytes.Equal(before, after) {
		t.Fatal("invalid event reached network transport")
	}
}

// TestNativeReadTimeout proves a real child cannot outlive the read deadline.
func TestNativeReadTimeout(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := command(ctx, t.TempDir(), "sleep", "5"); err == nil {
		t.Fatal("accepted timed-out read")
	}
	if time.Since(start) > 3*time.Second {
		t.Fatal("read exceeded native deadline")
	}
}

// TestReceiptJSON keeps the cross-job receipt lossless and structurally comparable.
func TestReceiptJSON(t *testing.T) {
	e, number, err := parseEvent([]byte(validEvent), repository, groupSHA, "merge_group")
	if err != nil {
		t.Fatal(err)
	}
	r, err := evaluate([]byte(validResponse), e, number)
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(r.receipt)
	if err != nil {
		t.Fatal(err)
	}
	var decoded receipt
	if err := json.Unmarshal(data, &decoded); err != nil || decoded != r.receipt {
		t.Fatal("receipt is not lossless")
	}
}

func TestWaitForTurnUsesSameCandidateAndCurrentParent(t *testing.T) {
	for _, replaced := range []bool{false, true} {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		initial := receipt{Entry: "original"}
		turns := []witness{
			{receipt: initial, main: sourceSHA, position: 2},
			{receipt: initial, main: sourceSHA, position: 1},
			{receipt: initial, main: baseSHA, position: 1},
		}
		if replaced {
			turns[2].Entry = "replacement"
		}
		var stdout bytes.Buffer
		read := func() (witness, error) {
			if len(turns) == 0 {
				t.Fatal("queue was read after reaching a terminal result")
			}
			current := turns[0]
			turns = turns[1:]
			return current, nil
		}
		err := waitForTurn(ctx, read, initial, baseSHA, time.Millisecond, &stdout)
		cancel()
		if len(turns) != 0 || (err != nil) != replaced {
			t.Fatalf("unexpected turn result (replaced=%t): %v, %d unread observations", replaced, err, len(turns))
		}
	}
}

func TestWaitForTurnRecoversOnlyFromTransportFailure(t *testing.T) {
	initial := receipt{Entry: "original"}
	// The production check never polls, even for a retryable transport error.
	for _, tc := range []struct {
		name     string
		readErr  error
		interval time.Duration
		reads    int
	}{
		{"poll retries transport", errQueueTransport, time.Millisecond, 2},
		{"poll refuses invalid witness", errors.New("queue entry was replaced"), time.Millisecond, 1},
		{"production refuses transport", errQueueTransport, 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			reads := 0
			read := func() (witness, error) {
				reads++
				if reads == 1 {
					return witness{}, tc.readErr
				}
				return witness{receipt: initial, main: baseSHA, position: 1}, nil
			}
			err := waitForTurn(ctx, read, initial, baseSHA, tc.interval, &bytes.Buffer{})
			if reads != tc.reads || (err == nil) != (tc.reads == 2) {
				t.Fatalf("read %d times, want %d, got %v", reads, tc.reads, err)
			}
		})
	}
}

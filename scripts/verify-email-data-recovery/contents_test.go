package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestContentsDifferencesAreOnlyCounted(t *testing.T) {
	names := []string{"total", "missing", "added", "blob", "thread", "mailboxes", "keywords", "received", "size", "message_id", "bytes"}
	for name, test := range map[string]struct {
		change func(*rehearsalMail)
		want   map[string]int
	}{
		"nothing":       {func(*rehearsalMail) {}, nil},
		"order":         {func(m *rehearsalMail) { slices.Reverse(m.mails) }, nil},
		"1.x keywords":  {func(m *rehearsalMail) { m.mails[0]["keywords"] = object{"notjunk": true, "$hasnoattachment": true} }, nil},
		"lost keyword":  {func(m *rehearsalMail) { m.mails[0]["keywords"] = object{"$hasattachment": true} }, map[string]int{"keywords": 1}},
		"added keyword": {func(m *rehearsalMail) { m.mails[0]["keywords"] = object{"NotJunk": true, "$seen": true} }, map[string]int{"keywords": 1}},
		"other keyword": {func(m *rehearsalMail) { m.mails[0]["keywords"] = object{"Junk": true} }, map[string]int{"keywords": 1}},
		"thread":        {func(m *rehearsalMail) { m.mails[0]["threadId"] = "u" }, map[string]int{"thread": 1}},
		"thread and id": {func(m *rehearsalMail) { m.mails[0]["threadId"], m.mails[0]["id"] = "u", "uail0" }, map[string]int{"thread": 1}},
		"id":            {func(m *rehearsalMail) { m.mails[0]["id"] = "uail0" }, map[string]int{"thread": 1}},
		"mailbox":       {func(m *rehearsalMail) { m.mails[0]["mailboxIds"] = object{"a": true, "b": true} }, map[string]int{"mailboxes": 1}},
		"time":          {func(m *rehearsalMail) { m.mails[0]["receivedAt"] = "2026-11-28T10:00:01Z" }, map[string]int{"received": 1}},
		"size":          {func(m *rehearsalMail) { m.mails[0]["size"] = float64(9) }, map[string]int{"size": 1}},
		"message id":    {func(m *rehearsalMail) { m.mails[0]["messageId"] = nil }, map[string]int{"message_id": 1}},
		"bytes":         {func(m *rehearsalMail) { m.contents["blob0"] = "x" }, map[string]int{"bytes": 1}},
		"unread bytes":  {func(m *rehearsalMail) { m.mails[0]["size"] = float64(5 << 20) }, map[string]int{"size": 1, "bytes": 1}},
		"missing":       {func(m *rehearsalMail) { m.mails = m.mails[:2] }, map[string]int{"missing": 1}},
		"another blob":  {func(m *rehearsalMail) { m.mails[0]["blobId"] = "blob1x"; m.contents["blob1x"] = "x" }, map[string]int{"blob": 1}},
		"added": {func(m *rehearsalMail) {
			extra := maps.Clone(m.mails[0])
			extra["id"], extra["blobId"], m.contents["blob9"] = "mail9", "blob9", "x"
			m.mails = append(m.mails, extra)
		}, map[string]int{"added": 1}},
		"two fields of two": {func(m *rehearsalMail) {
			m.mails[0]["threadId"], m.mails[1]["threadId"], m.mails[1]["size"] = "u", "u", float64(1)
		}, map[string]int{"thread": 2, "size": 1}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newRehearsal(t)
			person := contentsClient(t, f.mail)
			before, err := person.contents(t.Context())
			if err != nil || len(before) != 3 {
				t.Fatalf("%d messages: %v", len(before), err)
			}
			test.change(f.mail)
			after, err := person.contents(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			counts, equal := before.compare(after)
			want := make([]int, len(names))
			want[0] = 3
			for field, n := range test.want {
				want[slices.Index(names, field)] = n
			}
			if !slices.Equal(counts, want) || equal != (test.want == nil) {
				t.Fatalf("%v, want %v", counts, want)
			}
		})
	}
}

func contentsClient(t *testing.T, mail *rehearsalMail) *mailboxClient {
	t.Helper()
	person, _, err := copyClients(mail.url, "synthetic")
	if err != nil {
		t.Fatal(err)
	}
	person.account = "company-account"
	return person
}

// Only ASCII letters change case in 1.x, and no keyword may stand for another.
func TestComparedKeywords(t *testing.T) {
	got := comparedKeywords(object{"keywords": object{"$MailFlagBit0": true, "NotJunk": true, "ÆØ": true, "$HasAttachment": true, "a_B-1": false}})
	if want := (object{"$mailflagbit0": true, "notjunk": true, "ÆØ": true, "a_b-1": false}); !maps.Equal(got, want) {
		t.Fatal(got)
	}
}

// A verdict carries counts with fixed names, and nothing of a message.
func TestRehearsalReportsWhichFieldsDiffer(t *testing.T) {
	f := newRehearsal(t)
	f.onServer(func() {
		f.mail.mails[1]["keywords"] = object{"$private": true}
		f.mail.mails[2]["threadId"] = "private"
	})
	receipt, rc := f.run(t.Context())
	if rc != 2 || !strings.HasPrefix(receipt, "EMAIL_STORE_REHEARSAL=FAILED stage=server-contents-differ ") ||
		!strings.HasSuffix(receipt, " contents_missing=0 contents_added=0 differ_blob=0 differ_thread=1 differ_mailboxes=0 differ_keywords=1 differ_received=0 differ_size=0 differ_message_id=0 differ_bytes=0 cleanup=VERIFIED\n") || strings.Contains(receipt, "private") {
		t.Fatal(receipt)
	}
}

func TestContentsReadRefusalsNameTheStepAndTheKind(t *testing.T) {
	for kind, err := range map[string]error{
		"timeout": errors.Join(errMailboxTransport, errMailboxTimeout), "transport": errMailboxTransport, "limit": errMailboxResponse,
		"method": errMailboxMethod, "status": mailboxHTTPStatus(http.StatusInternalServerError), "shape": errors.New("ned@devantler.tech"),
	} {
		if got := refusedContents("get", err).Error(); got != "contents-read-get-"+kind {
			t.Errorf("%v: %s", err, got)
		}
	}
	for _, status := range []mailboxHTTPStatus{http.StatusTooManyRequests, http.StatusRequestEntityTooLarge} {
		if got := refusedContents("query", status).Error(); got != "contents-read-query-limit" {
			t.Errorf("%d: %s", status, got)
		}
	}
	for name, test := range map[string]struct {
		answer http.HandlerFunc
		kind   string
		is     error
	}{
		"late answer": {func(http.ResponseWriter, *http.Request) { time.Sleep(2 * time.Second) }, "timeout", errMailboxTransport},
		"late body": {func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "10")
			_, _ = w.Write([]byte("x"))
			_ = http.NewResponseController(w).Flush()
			time.Sleep(2 * time.Second)
		}, "timeout", errMailboxResponse},
		"cut body": {func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "10")
			_, _ = w.Write([]byte("x"))
		}, "transport", errMailboxResponse},
		"long answer": {func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(make([]byte, 4<<20+1)) }, "limit", errMailboxResponse},
		"method error": {func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"methodResponses":[["error",{"type":"x"},"proof"]]}`))
		}, "method", errMailboxMethod},
	} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(test.answer)
			defer server.Close()
			client, err := newMailboxClient(server.URL, "synthetic")
			if err != nil {
				t.Fatal(err)
			}
			// Only the late answers need a short timeout, and it leaves a wide margin
			// on both sides: the late body's headers must arrive within it, and both
			// late answers wait twice as long. Under the race detector on a busy
			// runner, a 200 ms timeout turned a 4 MiB answer's limit refusal into a
			// timeout.
			timeout := 10 * time.Second
			if test.kind == "timeout" {
				timeout = time.Second
			}
			client.account, client.http.Timeout = "company-account", timeout
			_, err = client.contents(t.Context())
			if err == nil || err.Error() != "contents-read-query-"+test.kind {
				t.Fatal(err)
			}
			// Every other mode still sees the part that failed.
			if _, err = client.call(t.Context(), "Email/query", nil); !errors.Is(err, test.is) {
				t.Fatal(err)
			}
		})
	}
	if timedOut(&net.OpError{Err: errors.New("x")}) || timedOut(nil) || !timedOut(fmt.Errorf("x: %w", context.DeadlineExceeded)) {
		t.Error("a timeout is not told from another error")
	}
	for name, change := range map[string]func(*rehearsalMail){
		"reader-contents-read-get-shape/repeated": func(m *rehearsalMail) { m.mails[1]["blobId"] = "blob0" },
		"reader-contents-read-get-shape/blob":     func(m *rehearsalMail) { m.mails[1]["blobId"] = "../x" },
		"reader-contents-read-get-shape/id":       func(m *rehearsalMail) { delete(m.mails[1], "id") },
	} {
		t.Run(name, func(t *testing.T) {
			f := newRehearsal(t)
			change(f.mail)
			d, person := &recoveryDriver{}, contentsClient(t, f.mail)
			stage, _, _ := strings.Cut(name, "/")
			if _, err := d.takeContents(t.Context(), "reader", person); err == nil || d.stage != stage {
				t.Fatalf("stage %s: %v", d.stage, err)
			}
		})
	}
}

func TestContentsReadOnlyTheNewestBytesAndEveryMessage(t *testing.T) {
	f := newRehearsal(t)
	f.mail.mails = nil
	for n := range contentMessages + 3 {
		blob := fmt.Sprintf("blob%d", n)
		f.mail.mails = append(f.mail.mails, object{"id": blob, "blobId": blob, "receivedAt": fmt.Sprintf("2026-11-28T10:00:%02dZ", n), "size": float64(1)})
		f.mail.contents[blob] = blob
	}
	person := contentsClient(t, f.mail)
	contents, err := person.contents(t.Context())
	read := 0
	for key, mark := range contents {
		if mark.fields[6] != [32]byte{} {
			read++
		} else if key != sha256.Sum256([]byte("blob0")) && key != sha256.Sum256([]byte("blob1")) && key != sha256.Sum256([]byte("blob2")) {
			t.Error("a newer message was not read")
		}
	}
	if err != nil || len(contents) != contentMessages+3 || read != contentMessages {
		t.Fatalf("%d messages, %d read: %v", len(contents), read, err)
	}
	for name, change := range map[string]func(result object){
		"short list": func(result object) { result["list"] = result["list"].([]any)[:1] },
		"not found":  func(result object) { result["notFound"] = []any{"x"} },
	} {
		answer := f.mail.answer
		f.mail.answer = func(method string, args object) object {
			result := answer(method, args)
			if method == "Email/get" {
				change(result)
			}
			return result
		}
		if _, err := person.contents(t.Context()); err == nil || err.Error() != "contents-read-get-shape" {
			t.Errorf("%s: %v", name, err)
		}
		f.mail.answer = answer
	}
	for _, mail := range f.mail.mails {
		mail["size"] = float64(4<<20 + 1)
	}
	if _, err := person.contents(t.Context()); err == nil || err.Error() != "contents-read-download-shape" {
		t.Errorf("nothing to read: %v", err)
	}
}

func TestDifferencesDoNotTellTheNumberOfMessages(t *testing.T) {
	var report rehearsalReport
	report.reportDifferences(append([]int{4321, 4321, 1000, 999}, make([]int, len(contentFields))...))
	if got := strings.Join(report.measures[:3], " "); got != "contents_missing=1000 contents_added=1000 differ_blob=999" || len(report.measures) != 3+len(contentFields) {
		t.Fatalf("a verdict would print %q", report.measures)
	}
}

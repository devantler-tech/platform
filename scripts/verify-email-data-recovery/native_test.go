package main

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

// The disposable native fixture uses example.test identities. Translate only
// authentication at the transport boundary; all production request encoding,
// response validation, content checks and cleanup run against the real server.
type fixtureIdentityTransport struct {
	base     http.RoundTripper
	password string
}

// The native shell fixture starts the pinned server with this generated reader
// security context, so removing a required capability changes actual execution.
func TestNativeRecoveryReaderSecurity(t *testing.T) {
	if os.Getenv("EMAIL_RECOVERY_NATIVE_TEST") != "1" {
		t.Skip("requires the isolated native Email fixture")
	}
	env := confirmedInvocation()
	i, err := authorizeDataRecovery(func(k string) string { return env[k] })
	if err != nil {
		t.Fatal("native fixture invocation refused")
	}
	image := fixtureImage
	if os.Getenv("EMAIL_RECOVERY_NATIVE_V1") == "1" {
		image = fixtureV1Image
	}
	reader := items(child(recoveryReader(i, image), "spec"), "containers")[0]
	encoded, err := json.Marshal(child(reader, "securityContext"))
	if err != nil || os.WriteFile("/proof/reader-security.json", encoded, 0600) != nil {
		t.Fatal("native reader security fixture unavailable")
	}
	command, _ := reader["command"].([]any)
	if len(command) != 3 || os.WriteFile("/proof/reader-command", []byte(command[2].(string)), 0600) != nil {
		t.Fatal("native reader command fixture unavailable")
	}
	if os.WriteFile("/proof/migrate-command", []byte(migrateScript), 0600) != nil {
		t.Fatal("native migration command fixture unavailable")
	}
}

func (f fixtureIdentityTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	cloned := request.Clone(request.Context())
	cloned.SetBasicAuth("maintainer@example.test", f.password)
	return f.base.RoundTrip(cloned)
}

// nativeAccount signs in to the fixture's account with one of its secrets.
func nativeAccount(t *testing.T, credential string) (context.Context, *mailboxClient) {
	t.Helper()
	if os.Getenv("EMAIL_RECOVERY_NATIVE_TEST") != "1" {
		t.Skip("requires the isolated native Email fixture")
	}
	data, err := os.ReadFile("/proof/" + credential) // #nosec G304 -- the fixture's own private file.
	if err != nil || len(data) < 16 || len(data) > 4096 {
		t.Fatal("native fixture credential unavailable")
	}
	password := strings.TrimSpace(string(data))
	client, err := newMailboxClient("http://127.0.0.1:8080", password)
	if err != nil {
		t.Fatal("native fixture endpoint refused")
	}
	client.http.Transport = fixtureIdentityTransport{base: client.http.Transport, password: password}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	t.Cleanup(cancel)
	if err = client.session(ctx); err != nil {
		t.Fatalf("native account session: %s", err)
	}
	return ctx, client
}

// TestNativeRecoveryPopulate gives the account what a real one holds, through
// the protocols mail and calendar apps use, with the kind of credential the
// proof signs in with. The events and the task change the calendar collection
// after its last calendar change.
func TestNativeRecoveryPopulate(t *testing.T) {
	ctx, client := nativeAccount(t, "client-password")
	calendar := "/dav/cal/maintainer@example.test/work"
	component := func(kind, uid, fields string) string {
		return "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//fixture//EN\r\nBEGIN:" + kind + "\r\nUID:" + uid +
			"\r\nDTSTAMP:20260101T000000Z\r\nSUMMARY:Synthetic\r\n" + fields + "END:" + kind + "\r\nEND:VCALENDAR\r\n"
	}
	for _, request := range []struct{ name, method, path, body string }{
		{"calendar", "MKCALENDAR", calendar, ""},
		{"event", http.MethodPut, calendar + "/event.ics", component("VEVENT", "event", "DTSTART:20260105T090000Z\r\nDTEND:20260105T100000Z\r\n")},
		{"recurring event", http.MethodPut, calendar + "/series.ics", component("VEVENT", "series", "DTSTART:20260106T090000Z\r\nDTEND:20260106T100000Z\r\nRRULE:FREQ=WEEKLY;COUNT=3\r\n")},
		{"task", http.MethodPut, calendar + "/task.ics", component("VTODO", "task", "DUE:20260107T090000Z\r\n")},
	} {
		if _, err := client.request(ctx, request.method, request.path, "text/calendar; charset=utf-8", []byte(request.body)); err != nil {
			t.Fatalf("native %s was not stored: %#v", request.name, err)
		}
	}
	// An app that lists the sending identities makes the server derive them.
	if _, err := client.call(ctx, "Identity/get", object{"ids": nil, "properties": []any{"id"}}); err != nil {
		t.Fatalf("native identities: %s", err)
	}
}

// nativeCensus takes a census twice. The pinned server answers every method of
// it; a repeated census of an unchanged store is identical and verifies against
// itself; and neither census made the server store anything.
func nativeCensus(ctx context.Context, t *testing.T, client *mailboxClient) storeCensus {
	t.Helper()
	feeds := func() (states [4]string) {
		for i, collection := range []string{"Mailbox", "Calendar", "CalendarEvent", "Identity"} {
			feed, err := client.changeFeed(ctx, collection)
			if err != nil {
				t.Fatalf("native %s feed: %s", collection, err)
			}
			states[i] = feed.state
		}
		return states
	}
	before := feeds()
	census, err := client.census(ctx)
	if err != nil {
		t.Fatalf("native store census: %s", err)
	}
	repeated, err := client.census(ctx)
	if err != nil || repeated != census {
		t.Fatal("native store census changed without a write")
	}
	if feeds() != before {
		t.Fatal("native store census changed the store")
	}
	if _, err = censusVerdicts(census, census, repeated); err != nil {
		t.Fatalf("native store census verdicts: %s", err)
	}
	return census
}

// TestNativeRecoveryPopulatedCensus runs against a freshly started server, whose
// cache no longer knows which change was the last calendar change: the serving
// one, and the restored copy in the recovery mode of the proof's reader.
func TestNativeRecoveryPopulatedCensus(t *testing.T) {
	ctx, client := nativeAccount(t, "client-password")
	client.disposable = os.Getenv("EMAIL_RECOVERY_NATIVE_COPY") == "1"
	census := nativeCensus(ctx, t, client)
	// The server's own calendar, the populated one, and one identity per address.
	if census.calendars != 2 || census.events != 2 || census.tasks != 1 || census.identities != 3 {
		t.Fatalf("native populated census miscounted its synthetic store: %+v", census)
	}
	t.Logf("EMAIL_RECOVERY_NATIVE_CENSUS=PASS copy=%t", client.disposable)
}

// TestNativeNightlyCopy reads the restored copy as the check of the nightly copy does:
// as the copy's own recovery administrator, with no secret of the account.
func TestNativeNightlyCopy(t *testing.T) {
	if os.Getenv("EMAIL_RECOVERY_NATIVE_TEST") != "1" {
		t.Skip("requires the isolated native Email fixture")
	}
	client, err := newMailboxClient("http://127.0.0.1:8080", "synthetic-reader-only")
	if err != nil {
		t.Fatal("native fixture endpoint refused")
	}
	client.user, client.disposable = "maintainer@example.test%reader", true
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	if err = client.session(ctx); err != nil {
		t.Fatalf("native copy session: %s", err)
	}
	contents, err := client.contents(ctx)
	if err != nil {
		t.Fatalf("native copy contents: %s", err)
	}
	if census := nativeCensus(ctx, t, client); census.mailboxes == 0 || census.messages != len(contents) {
		t.Fatalf("native copy holds %d messages, and its census says %+v", len(contents), census)
	}
}

func TestNativeRecoveryMarkerLifecycle(t *testing.T) {
	ctx, client := nativeAccount(t, "inputs/maintainer-password")
	nonce, err := randomRecoveryValue()
	if err != nil {
		t.Fatal("native nonce unavailable")
	}
	marker, err := client.createMarker(ctx, nonce)
	if err != nil {
		if marker != nil && marker.identity.email != "" {
			logNativeMessageShape(ctx, t, client, marker.identity)
		}
		t.Fatalf("native marker creation: %s", err)
	}
	if _, err = client.verifyMessage(ctx, marker.identity); err != nil {
		t.Fatalf("native marker read: %s", err)
	}
	nativeCensus(ctx, t, client)
	if err = client.cleanupMarker(ctx, marker); err != nil {
		t.Fatalf("native marker cleanup: %s", err)
	}
	t.Log("EMAIL_RECOVERY_NATIVE_MARKER=PASS draft=VERIFIED read=VERIFIED cleanup=VERIFIED")
}

// Failure diagnostics reveal only comparisons and types from synthetic data.
// No message content, identifier or credential is written to CI output.
func logNativeMessageShape(ctx context.Context, t *testing.T, client *mailboxClient, expected messageIdentity) {
	t.Helper()
	result, err := client.call(ctx, "Email/get", object{"ids": []any{expected.email}, "properties": []any{"id", "blobId", "messageId", "mailboxIds", "textBody", "bodyValues"}, "fetchTextBodyValues": true})
	if err != nil {
		return
	}
	messages := items(result, "list")
	if len(messages) != 1 {
		t.Logf("NATIVE_MESSAGE_SHAPE count=%d state_present=%t", len(messages), text(result, "state") != "")
		return
	}
	m := messages[0]
	ids, _ := m["messageId"].([]any)
	idMatches := len(ids) == 1 && ids[0] == expected.messageID
	parts := items(m, "textBody")
	if len(parts) != 1 {
		t.Logf("NATIVE_MESSAGE_SHAPE text_parts=%d", len(parts))
		return
	}
	body := child(child(m, "bodyValues"), text(parts[0], "partId"))
	t.Logf("NATIVE_MESSAGE_SHAPE id_match=%t blob_match=%t message_id_match=%t mailbox_match=%t body_match=%t truncated_type=%T encoding_type=%T state_present=%t", text(m, "id") == expected.email, text(m, "blobId") == expected.blob, idMatches, child(m, "mailboxIds")[expected.mailbox] == true, strings.TrimRight(text(body, "value"), "\r\n") == expected.body, body["isTruncated"], body["isEncodingProblem"], text(result, "state") != "")
}

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// sourceMailbox is a censusStore that also holds the diagnostic message. A
// refused method answers as the pinned server answers a method error.
type sourceMailbox struct {
	*censusStore
	box, message object
	foreign      bool
	// refuse names a method, or a method and its operation, that is refused. It
	// is refused before anything is stored, or after it with lostReply.
	refuse    string
	lostReply bool
	// afterMarker limits the refusal to requests made while the message exists,
	// and once limits it to the first request.
	afterMarker, once bool
	// onRefusal runs when the refusal happens.
	onRefusal func()
}

// requestName is a method, with the operation where it has one.
func requestName(method string, args object) string {
	for _, operation := range []string{"create", "destroy"} {
		if args[operation] != nil {
			return method + " " + operation
		}
	}
	return method
}

func sourceMailboxFixture(t *testing.T) (*sourceMailbox, *mailboxClient) {
	t.Helper()
	m := &sourceMailbox{censusStore: censusFixture()}
	m.answer = m.operation
	m.mutate = func(method string, args, result object) {
		if m.refuse != requestName(method, args) || (m.afterMarker && m.message == nil) {
			return
		}
		if m.once {
			m.refuse = ""
		}
		if m.onRefusal != nil {
			m.onRefusal()
		}
		clear(result)
	}
	return m, m.serve(t)
}

// operation answers the diagnostic message's methods and leaves the rest to the
// census store.
func (m *sourceMailbox) operation(method string, args object) object {
	create := child(child(args, "create"), "proof")
	stored := m.refuse != requestName(method, args) || m.lostReply
	switch method {
	case "Mailbox/set":
		if args["create"] != nil {
			if stored {
				m.box = create
				m.mailboxes++
			}
			return object{"created": object{"proof": object{"id": "marker-box"}}}
		}
		if stored {
			m.box = nil
			m.mailboxes--
		}
		return object{"destroyed": args["destroy"]}
	case "Email/set":
		if args["create"] != nil {
			if stored {
				m.message = create
				m.messages++
			}
			return object{"created": object{"proof": object{"id": "marker-mail", "blobId": "marker-blob"}}}
		}
		if stored {
			m.message = nil
			m.messages--
		}
		return object{"destroyed": args["destroy"]}
	case "Email/get":
		body := text(child(child(m.message, "bodyValues"), "verification"), "value")
		return object{"state": "e1", "list": []any{object{"id": "marker-mail", "blobId": "marker-blob", "messageId": m.message["header:Message-ID:asMessageIds"], "mailboxIds": m.message["mailboxIds"], "textBody": []any{object{"partId": "1"}}, "bodyValues": object{"1": object{"value": body + "\r\n"}}}}}
	case "Mailbox/get":
		return object{"state": "m1", "list": []any{object{"id": "marker-box", "name": m.box["name"], "isSubscribed": m.box["isSubscribed"]}}}
	case "Email/query":
		if args["filter"] == nil {
			return nil
		}
		ids := []any{}
		if m.message != nil {
			ids = append(ids, "marker-mail")
		}
		if m.foreign {
			ids = append(ids, "foreign-mail")
		}
		return object{"ids": ids, "total": float64(len(ids))}
	}
	return nil
}

func (m *sourceMailbox) wrote() bool {
	for _, method := range m.methods {
		if strings.HasSuffix(method, "/set") {
			return true
		}
	}
	return false
}

// sourceAPI serves the fixed objects a preflight reads and refuses every write.
type sourceAPI struct{ objects map[string]object }

func (a sourceAPI) call(_ context.Context, _ []byte, args ...string) ([]byte, error) {
	if args[0] != "get" {
		return nil, errors.New("refused-write")
	}
	if o, found := a.objects["list "+args[1]]; found && strings.HasPrefix(args[2], "--") {
		return json.Marshal(o)
	}
	if o, found := a.objects[args[1]]; found {
		return json.Marshal(o)
	}
	return nil, nil
}

// TestRecoveryForwarderChild stands in for kubectl's port-forward: requests pass
// through it only while it runs.
func TestRecoveryForwarderChild(_ *testing.T) {
	target, err := url.Parse(os.Getenv("EMAIL_RECOVERY_FORWARD_TARGET"))
	if err != nil || target.Host == "" {
		return
	}
	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		os.Exit(3)
	}
	time.AfterFunc(30*time.Second, func() { os.Exit(3) })
	fmt.Printf("Forwarding from %s -> 8080\n", listener.Addr())
	server := &http.Server{Handler: httputil.NewSingleHostReverseProxy(target), ReadHeaderTimeout: 10 * time.Second}
	_ = server.Serve(listener)
}

// forwardSource puts the stand-in on the path and binds a driver to the mailbox.
func forwardSource(t *testing.T, client *mailboxClient) (*recoveryDriver, sourceAPI) {
	t.Helper()
	t.Chdir("../..")
	testbin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	script := "#!/bin/sh\nexec '" + strings.ReplaceAll(testbin, "'", "'\\''") + "' -test.run='^TestRecoveryForwarderChild$'\n"
	if err = os.WriteFile(filepath.Join(bin, "kubectl"), []byte(script), 0o700); err != nil { // #nosec G306 -- the stand-in must be executable.
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	t.Setenv("EMAIL_RECOVERY_FORWARD_TARGET", client.endpoint)
	pod, pvc, pv := servingFixture()
	items(child(pod, "spec"), "containers")[0]["image"] = fixtureImage
	api := sourceAPI{objects: map[string]object{"Pod": pod, "PersistentVolumeClaim": pvc, "PersistentVolume": pv}}
	d := &recoveryDriver{k: api, image: fixtureImage, refs: map[string]ownedReference{}, stage: "preflight"}
	d.source, err = d.readSource(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return d, api
}

// Each part of a census refuses under its own name, for either store, and the
// names are the whole set: a receipt carries one of them and nothing else.
func TestCensusRefusalsNameTheirPart(t *testing.T) {
	for method, part := range map[string]string{
		"Mailbox/changes":       "mailboxes",
		"Mailbox/query":         "mailboxes",
		"Email/query":           "messages",
		"Calendar/changes":      "calendars",
		"Calendar/get":          "calendars",
		"CalendarEvent/query":   "calendar-objects",
		"CalendarEvent/get":     "calendar-objects",
		"CalendarEvent/changes": "calendar-objects",
		"Identity/changes":      "identities",
		"Identity/get":          "identities",
		"SieveScript/query":     "filters",
		"VacationResponse/get":  "vacation",
	} {
		t.Run(method, func(t *testing.T) {
			m, client := sourceMailboxFixture(t)
			m.refuse, client.disposable = method, true
			if method == "CalendarEvent/changes" {
				m.calendars = 0
			}
			for _, store := range []string{"source", "reader"} {
				d := &recoveryDriver{}
				if _, err := d.takeCensus(t.Context(), store, client); err == nil || d.stage != store+"-census-"+part {
					t.Fatalf("refused %s ended at stage %q: %v", method, d.stage, err)
				}
			}
		})
	}
}

// The preflight and the full run open the source the same way: the census comes
// with the session, before anything is written.
func TestOpeningTheSourceTakesACensus(t *testing.T) {
	for name, want := range map[string]string{"": "", "Calendar/get": "source-census-calendars"} {
		t.Run("refused "+name, func(t *testing.T) {
			m, client := sourceMailboxFixture(t)
			m.refuse = name
			d, _ := forwardSource(t, client)
			original, stop, err := d.connectSource(t.Context(), "synthetic-account-passphrase")
			if m.wrote() {
				t.Fatal("opening the source wrote to it")
			}
			if want != "" {
				if err == nil || d.stage != want {
					t.Fatalf("a source that cannot be counted was opened, at stage %q: %v", d.stage, err)
				}
				return
			}
			if err != nil || original.account != "company-account" {
				t.Fatalf("a countable source was refused at stage %q: %v", d.stage, err)
			}
			stop()
			if !slices.Contains(m.methods, "VacationResponse/get") {
				t.Fatalf("the source was opened without a complete census: %v", m.methods)
			}
		})
	}
}

// Until a backup is requested, only the diagnostic message exists. A refusal
// removes it, and the run counts as not started only when the removal is verified.
func TestARefusalBeforeTheBackupRemovesTheMarker(t *testing.T) {
	for _, test := range []struct {
		name, refuse, stage         string
		lost, once, cancel, foreign bool
		started, leftBox, leftEmail bool
	}{
		{name: "counted", stage: "source-census", started: true, leftBox: true, leftEmail: true},
		{name: "census refused", refuse: "Calendar/get", stage: "source-census-calendars"},
		{name: "run cancelled during the census", refuse: "Calendar/get", cancel: true, stage: "source-census-calendars"},
		{name: "message not read back at first", refuse: "Email/get", once: true, stage: "source-marker"},
		{name: "message not read back", refuse: "Email/get", stage: "source-marker", started: true, leftBox: true, leftEmail: true},
		{name: "folder refused", refuse: "Mailbox/set create", stage: "source-marker", started: true},
		{name: "folder reply lost", refuse: "Mailbox/set create", lost: true, stage: "source-marker", started: true, leftBox: true},
		{name: "message refused", refuse: "Email/set create", stage: "source-marker", started: true, leftBox: true},
		{name: "message reply lost", refuse: "Email/set create", lost: true, stage: "source-marker", started: true, leftBox: true, leftEmail: true},
		{name: "foreign message in the folder", refuse: "Calendar/get", foreign: true, stage: "source-census-calendars", started: true, leftBox: true, leftEmail: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			m, client := sourceMailboxFixture(t)
			m.refuse, m.lostReply, m.once, m.foreign = test.refuse, test.lost, test.once, test.foreign
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if test.cancel {
				m.onRefusal = cancel
			}
			before := *m.censusStore
			d := &recoveryDriver{}
			marker, census, err := d.markSource(ctx, client)
			if (err == nil) != (test.refuse == "") {
				t.Fatalf("unexpected outcome at stage %q: %v", d.stage, err)
			}
			if d.stage != test.stage || d.started != test.started || (m.box != nil) != test.leftBox || (m.message != nil) != test.leftEmail {
				t.Fatalf("stage=%s started=%t folder left=%t message left=%t", d.stage, d.started, m.box != nil, m.message != nil)
			}
			if err == nil && (marker == nil || census.mailboxes != before.mailboxes+1 || census.messages != before.messages+1) {
				t.Fatalf("the census did not count the diagnostic message: %+v", census)
			}
		})
	}
}

// A verified removal needs every step of it. One that stops halfway leaves the
// run started, so its receipt does not claim that nothing is left.
func TestAnIncompleteMarkerRemovalKeepsTheRunStarted(t *testing.T) {
	for refuse, left := range map[string]string{"Email/set destroy": "message", "Mailbox/get": "folder", "Mailbox/set destroy": "folder"} {
		for _, lost := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s lost=%t", refuse, lost), func(t *testing.T) {
				m, client := sourceMailboxFixture(t)
				m.refuse, m.lostReply = refuse, lost
				failing := m.mutate
				m.mutate = func(method string, args, result object) {
					if method == "Calendar/get" {
						clear(result)
					}
					failing(method, args, result)
				}
				d := &recoveryDriver{}
				if _, _, err := d.markSource(t.Context(), client); err == nil || !d.started {
					t.Fatalf("a run that may have left a %s counts as not started: %v", left, err)
				}
			})
		}
	}
}

// The forwarding to the source outlives a cancelled run until it is stopped, so
// the message can still be removed through it.
func TestACancelledRunRemovesItsMarkerThroughTheForward(t *testing.T) {
	m, client := sourceMailboxFixture(t)
	d, _ := forwardSource(t, client)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	original, stop, err := d.connectSource(ctx, "synthetic-account-passphrase")
	if err != nil {
		t.Fatalf("stage %s: %v", d.stage, err)
	}
	m.refuse = "Calendar/get"
	m.onRefusal = func() {
		cancel()
		time.Sleep(200 * time.Millisecond)
	}
	if _, _, err = d.markSource(ctx, original); err == nil || d.started || m.box != nil || m.message != nil {
		t.Fatalf("a cancelled run left its message: started=%t %v", d.started, err)
	}
	stop()
	if err = original.session(t.Context()); err == nil {
		t.Fatal("stopping did not end the forwarding")
	}
}

// The receipts of both modes, through the whole command. The credential loader
// accepts only its fixed memory-backed directory, which exists on Linux.
func TestRecoveryReceiptsReportTheCensusAndWhatIsLeft(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the protected credential directory is Linux memory-backed storage")
	}
	const preflight = recoveryPreflightConfirm
	const full = "verify-email-data-recovery"
	for _, test := range []struct {
		name, confirm, refuse, want                               string
		afterMarker, lost, writes, left, scheduled, missingPolicy bool
		rc                                                        int
	}{
		{name: "preflight", confirm: preflight, want: "EMAIL_DATA_RECOVERY_PREFLIGHT=PASS source-session=VERIFIED source-census=VERIFIED writes=0"},
		{name: "preflight refused", confirm: preflight, refuse: "Calendar/get", want: "EMAIL_DATA_RECOVERY_PREFLIGHT=UNVERIFIED stage=source-census-calendars writes=0", rc: 2},
		{name: "refused before the marker", confirm: full, refuse: "Identity/changes", want: "EMAIL_DATA_RECOVERY=UNVERIFIED stage=source-census-identities cleanup=NOT_STARTED", rc: 2},
		{name: "volume policy unavailable", confirm: full, missingPolicy: true, want: "EMAIL_DATA_RECOVERY=UNVERIFIED stage=backup-volume-policy cleanup=NOT_STARTED", rc: 2},
		{name: "refused after the marker", confirm: full, refuse: "Calendar/get", afterMarker: true, writes: true, want: "EMAIL_DATA_RECOVERY=UNVERIFIED stage=source-census-calendars cleanup=NOT_STARTED", rc: 2},
		{name: "marker reply lost", confirm: full, refuse: "Email/set create", lost: true, writes: true, left: true, want: "EMAIL_DATA_RECOVERY=UNVERIFIED stage=source-marker cleanup=RETAINED", rc: 2},
		{name: "rehearsal without a candidate", confirm: rehearsalConfirm, want: "EMAIL_STORE_REHEARSAL=UNVERIFIED stage=candidate-image cleanup=NOT_STARTED", rc: 2},
		{name: "proof near a backup", confirm: full, scheduled: true, want: "EMAIL_DATA_RECOVERY=UNVERIFIED stage=backup-scheduled cleanup=NOT_STARTED", rc: 2},
		{name: "rehearsal near a backup", confirm: rehearsalConfirm, scheduled: true, want: "EMAIL_STORE_REHEARSAL=UNVERIFIED stage=backup-scheduled cleanup=NOT_STARTED", rc: 2},
		{name: "nightly copy without a backup", confirm: nightlyCopyConfirm, want: "EMAIL_NIGHTLY_COPY=UNVERIFIED stage=backup-selection cleanup=NOT_STARTED", rc: 2},
		{name: "nightly copy near a backup", confirm: nightlyCopyConfirm, scheduled: true, want: "EMAIL_NIGHTLY_COPY=UNVERIFIED stage=backup-scheduled cleanup=NOT_STARTED", rc: 2},
		{name: "preflight near a backup", confirm: preflight, scheduled: true, want: "EMAIL_DATA_RECOVERY_PREFLIGHT=PASS source-session=VERIFIED source-census=VERIFIED writes=0"},
		{name: "backup requested", confirm: full, writes: true, left: true, want: "EMAIL_DATA_RECOVERY=UNVERIFIED stage=backup cleanup=RETAINED", rc: 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			m, client := sourceMailboxFixture(t)
			m.refuse, m.afterMarker, m.lostReply = test.refuse, test.afterMarker, test.lost
			_, api := forwardSource(t, client)
			// The whole command reads the declared image itself, so the Pod must run it.
			api.objects["Pod"], api.objects["PersistentVolumeClaim"], api.objects["PersistentVolume"] = declaredServing(t)
			api.objects["Deployment"] = object{"metadata": object{"name": "velero"}, "spec": object{"template": object{"spec": object{"containers": []any{object{"name": "velero", "image": "velero/velero:v1.18.5"}}}}}}
			api.objects["list backups.velero.io"], api.objects["list schedules.velero.io"] = object{"items": []any{}}, object{"items": []any{object{"spec": object{"paused": !test.scheduled, "schedule": "* * * * *"}, "metadata": object{"creationTimestamp": "2026-01-01T00:00:00Z"}}}}
			api.objects["backupstoragelocations.velero.io"] = object{"metadata": object{"name": "default"}, "status": object{"phase": "Available"}}
			api.objects["backuprepositories.velero.io"] = object{"metadata": object{"name": "private-mail-default-kopia"}, "spec": object{"volumeNamespace": "private-mail", "backupStorageLocation": "default", "repositoryType": "kopia"}, "status": object{"phase": "Ready"}}
			if !test.missingPolicy {
				api.objects["ConfigMap"] = object{
					"metadata": object{"name": "velero-daily-volume-policies", "namespace": "velero"},
					"data":     object{"policy.yaml": "version: v1\nvolumePolicies:\n  - conditions:\n      volumeTypes: [emptyDir]\n    action:\n      type: skip\n"},
				}
			}
			env := confirmedInvocation()
			env["GITHUB_ACTIONS"], env["EMAIL_DATA_RECOVERY_CONFIRM"] = "true", test.confirm
			env["KUBECONFIG"], env[mailboxPasswordFile] = privateCredentials(t)
			if test.confirm == rehearsalConfirm || test.confirm == nightlyCopyConfirm {
				pinned := candidatePin
				t.Cleanup(func() { candidatePin = pinned })
				candidatePin = ""
				delete(env, mailboxPasswordFile)
			}
			var output bytes.Buffer
			rc := runRecovery(t.Context(), func(k string) string { return env[k] }, api, &output)
			if rc != test.rc || output.String() != test.want+"\n" {
				t.Fatalf("exit %d, receipt %q", rc, output.String())
			}
			if m.wrote() != test.writes || (m.box != nil || m.message != nil) != test.left {
				t.Fatalf("mailbox written=%t, message left=%t", m.wrote(), m.message != nil)
			}
		})
	}
}

// declaredServing is the Pod of the declared image, with that generation's claim and volume.
func declaredServing(t *testing.T) (object, object, object) {
	t.Helper()
	image, err := loadRecoveryImage()
	if err != nil {
		t.Fatal(err)
	}
	pod, pvc, pv := servingFixture()
	if storeV1(image) {
		pod, pvc, pv = v1ServingFixture()
	}
	items(child(pod, "spec"), "containers")[0]["image"] = image
	return pod, pvc, pv
}

// privateCredentials writes the two private files the workflow hands over.
func privateCredentials(t *testing.T) (kubeconfig, password string) {
	t.Helper()
	directory, err := os.MkdirTemp("/dev/shm", "email-data-recovery.")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(directory) })
	server := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(server.Close)
	authority := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	config, err := json.Marshal(object{
		"apiVersion": "v1", "kind": "Config",
		"clusters": []any{object{"name": "prod", "cluster": object{"server": server.URL, "certificate-authority-data": authority}}},
		"users":    []any{object{"name": "fixture", "user": object{"token": "private-fixture-token"}}},
		"contexts": []any{object{"name": "admin@prod", "context": object{"cluster": "prod", "user": "fixture"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	kubeconfig, password = filepath.Join(directory, "kubeconfig"), filepath.Join(directory, "app-password")
	for path, data := range map[string][]byte{kubeconfig: config, password: []byte("synthetic-account-passphrase\n")} {
		if err = os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return kubeconfig, password
}

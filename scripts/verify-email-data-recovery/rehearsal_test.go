package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/devantler-tech/platform/internal/namespaceinventory"
	"gopkg.in/yaml.v3"
)

const (
	rehearsalMeasured = "Email store migrated and verified; the new volume is marked as made by 1.x.\nrehearsal seconds=65 source_mib=190 target_mib=210 peak_mib=340 tmp_mib=40 memory_mib=512 held_mib=300\n"
	rehearsalReadback = "Email configuration verified; recovery process stopped.\n"
)

func rehearsalInvocation(t *testing.T) invocation {
	t.Helper()
	env := confirmedInvocation()
	env["EMAIL_DATA_RECOVERY_CONFIRM"] = rehearsalConfirm
	i, err := authorizeDataRecovery(func(k string) string { return env[k] })
	if err != nil || !i.rehearsal || i.readOnly {
		t.Fatalf("the confirmed rehearsal did not get its own scope: %v", err)
	}
	return i
}

// rehearsalCluster stands in for the API server, the storage and Velero's data mover.
// Each step's Pod ends as the test says.
type rehearsalCluster struct {
	t       *testing.T
	objects map[string]object
	paths   map[string]string
	created []string
	serial  int
	status  func(pod object) object
	log     func(pod string) string
	// lost is the kind whose create answer never arrives.
	lost string
	// unscheduled leaves the migration's volume unbound.
	unscheduled bool
	onDelete    func(object)
	onCreate    func(string)
}

func (c *rehearsalCluster) bind(namespace, claim string) {
	pvc := c.objects[cleanupKey("PersistentVolumeClaim", namespace, claim)]
	name, uid := "pvc-"+claim, text(child(pvc, "metadata"), "uid")
	child(pvc, "spec")["volumeName"], pvc["status"] = name, object{"phase": "Bound"}
	// Longhorn makes as many copies as the storage class says.
	replicas, err := strconv.Atoi(text(child(c.objects[cleanupKey("StorageClass", "", namespace)], "parameters"), "numberOfReplicas"))
	if err != nil {
		c.t.Error("the volume has no storage class")
	}
	csi := object{"driver": "driver.longhorn.io", "volumeHandle": name}
	setScratchKeyRefs(csi, namespace)
	c.objects[cleanupKey("PersistentVolume", "", name)] = object{"metadata": object{"name": name, "uid": "pv-" + claim}, "spec": object{"claimRef": object{"namespace": namespace, "name": claim, "uid": uid}, "persistentVolumeReclaimPolicy": "Delete", "csi": csi}}
	c.objects[cleanupKey("volumes.longhorn.io", "longhorn-system", name)] = object{"metadata": object{"name": name, "uid": "volume-" + claim}, "spec": object{"encrypted": true, "numberOfReplicas": float64(replicas), "dataEngine": "v2"}}
}

func (c *rehearsalCluster) call(_ context.Context, input []byte, args ...string) ([]byte, error) {
	namespace := ""
	for _, arg := range args {
		if value, ok := strings.CutPrefix(arg, "--namespace="); ok {
			namespace = value
		}
	}
	switch args[0] {
	case "get":
		kind := fixtureReadKind(args[1])
		if strings.Contains(kind, ",") || len(args) > 2 && strings.HasPrefix(args[2], "--") {
			found := []any{}
			for _, o := range c.objects {
				in := text(o, "kind") == kind || strings.Contains(kind, ",") && text(o, "kind") != "DataDownload"
				if in && text(child(o, "metadata"), "namespace") == namespace {
					found = append(found, o)
				}
			}
			return json.Marshal(object{"items": found})
		}
		o, found := c.objects[cleanupKey(kind, namespace, args[2])]
		if !found {
			return nil, nil
		}
		if kind == "Pod" && namespace != "private-mail" {
			o["status"] = c.status(o)
		}
		return json.Marshal(o)
	case "create":
		var o object
		if json.Unmarshal(input, &o) != nil {
			return nil, errors.New("manifest")
		}
		m := child(o, "metadata")
		kind, name := text(o, "kind"), text(m, "name")
		c.created = append(c.created, kind+"/"+name)
		if c.onCreate != nil {
			defer c.onCreate(kind + "/" + name)
		}
		if kind == c.lost {
			return nil, errors.New("lost")
		}
		c.serial++
		m["uid"] = fmt.Sprintf("uid-%d", c.serial)
		m["creationTimestamp"] = time.Now().UTC().Format(time.RFC3339)
		c.objects[cleanupKey(kind, text(m, "namespace"), name)] = o
		plural := map[string]string{"Namespace": "api/v1/namespaces", "StorageClass": "apis/storage.k8s.io/v1/storageclasses"}[kind]
		if text(m, "namespace") != "" {
			api := map[string]string{"CiliumNetworkPolicy": "apis/cilium.io/v2", "DataDownload": "apis/velero.io/v2alpha1"}[kind]
			if api == "" {
				api = "api/v1"
			}
			plural = api + "/namespaces/" + text(m, "namespace") + "/" + strings.ToLower(kind) + "s"
			if kind == "CiliumNetworkPolicy" {
				plural = api + "/namespaces/" + text(m, "namespace") + "/ciliumnetworkpolicies"
			}
		}
		c.paths["/"+plural+"/"+name] = cleanupKey(kind, text(m, "namespace"), name)
		switch {
		case kind == "DataDownload":
			c.bind(text(child(child(o, "spec"), "targetVolume"), "namespace"), "data")
			o["status"] = object{"phase": "Completed", "progress": object{"totalBytes": float64(10), "bytesDone": float64(10)}}
		case kind == "Pod" && name == "migrate" && !c.unscheduled:
			c.bind(text(m, "namespace"), migratedClaim)
		}
		return json.Marshal(o)
	case "delete":
		key, found := c.paths[strings.TrimPrefix(args[1], "--raw=")]
		var options object
		if !found || json.Unmarshal(input, &options) != nil || text(child(options, "preconditions"), "uid") != text(child(c.objects[key], "metadata"), "uid") {
			return nil, errors.New("foreign-delete")
		}
		o := c.objects[key]
		delete(c.objects, key)
		if text(o, "kind") == "PersistentVolumeClaim" {
			name := "pvc-" + text(child(o, "metadata"), "name")
			delete(c.objects, cleanupKey("PersistentVolume", "", name))
			delete(c.objects, cleanupKey("volumes.longhorn.io", "longhorn-system", name))
		}
		if c.onDelete != nil {
			c.onDelete(o)
		}
		return []byte(`{}`), nil
	case "logs":
		return []byte(c.log(args[1])), nil
	}
	return nil, errors.New("unexpected-operation")
}

// rehearsalMail is the restored copy's server: the mailbox, and its recovery administrator.
type rehearsalMail struct {
	*sourceMailbox
	users  map[string]bool
	queued []any
	// queueTotal replaces the number of waiting messages.
	queueTotal int
	rules      int
	accounts   []any
	mails      []object
	contents   map[string]string
	url        string
}

func (m *rehearsalMail) serve(t *testing.T) string {
	t.Helper()
	person := m.sourceMailbox.serve(t)
	inner := m.answer
	m.answer = func(method string, args object) object {
		if method == "Email/query" && args["sort"] != nil {
			ids := []any{}
			for _, mail := range m.mails[int(args["position"].(float64)):] {
				ids = append(ids, mail["id"])
			}
			return object{"queryState": "q", "ids": ids[:min(len(ids), 2)], "total": float64(len(m.mails))}
		}
		if ids, _ := args["ids"].([]any); method == "Email/get" {
			list := []any{}
			for _, mail := range m.mails {
				if slices.Contains(ids, mail["id"]) {
					list = append(list, mail)
				}
			}
			return object{"list": list, "notFound": []any{}}
		}
		if method == "Mailbox/get" {
			return object{"list": []any{object{"id": "marker-box", "name": m.box["name"]}}}
		}
		return inner(method, args)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz/ready" {
			return
		}
		user, _, _ := r.BasicAuth()
		m.users[user] = true
		if blob, download := strings.CutPrefix(r.URL.Path, "/jmap/download/company-account/"); download {
			_, _ = w.Write([]byte(m.contents[strings.TrimSuffix(blob, "/message")]))
			return
		}
		var body bytes.Buffer
		_, _ = body.ReadFrom(r.Body)
		var request object
		_ = json.Unmarshal(body.Bytes(), &request)
		if calls, _ := request["methodCalls"].([]any); len(calls) != 0 && strings.HasPrefix(calls[0].([]any)[0].(string), "x:") {
			responses := []any{}
			for _, raw := range calls {
				call := raw.([]any)
				var result object
				total := func(n int) object {
					return object{"queryState": "n", "ids": []any{}, "total": float64(n)}
				}
				switch call[0] {
				case "x:Account/get":
					result = object{"list": m.accounts}
				case "x:Domain/get":
					result = object{"list": []any{object{"id": "b", "name": "devantler.tech"}}}
				case "x:QueuedMessage/query":
					ids := []any{}
					for n := range m.queued {
						ids = append(ids, fmt.Sprint(n))
					}
					result = object{"queryState": "n", "ids": ids, "total": float64(len(ids) + m.queueTotal)}
				case "x:QueuedMessage/get":
					result = object{"list": m.queued, "notFound": []any{}}
					if m.refuse == "x:QueuedMessage/get" {
						result["notFound"] = []any{"0"}
					}
				case "x:SpamRule/query":
					result = total(m.rules)
				case "x:Task/set":
					result = object{"notCreated": object{"rules": object{"type": "forbidden"}}}
					if m.rules = rehearsalSpamRules; m.refuse != "x:Task/set" {
						result = object{"created": object{"rules": object{"id": "task"}}}
					}
				default:
					result = total(3)
				}
				responses = append(responses, []any{call[0], result, call[2]})
			}
			_ = json.NewEncoder(w).Encode(object{"methodResponses": responses})
			return
		}
		forwarded, _ := http.NewRequestWithContext(r.Context(), r.Method, person.endpoint+r.URL.Path, &body)
		response, err := http.DefaultClient.Do(forwarded)
		if err != nil {
			http.Error(w, "fixture", http.StatusBadGateway)
			return
		}
		defer func() { _ = response.Body.Close() }()
		w.WriteHeader(response.StatusCode)
		var answered bytes.Buffer
		_, _ = answered.ReadFrom(response.Body)
		_, _ = w.Write(answered.Bytes())
	}))
	m.url = server.URL
	t.Cleanup(server.Close)
	return server.URL
}

func copiedAccountsFixture() []any {
	account := func(id, name, role string, aliases object) object {
		return object{"id": id, "name": name, "@type": "User", "domainId": "b", "roles": object{"@type": role}, "aliases": aliases}
	}
	return []any{
		account("d", "ned", "User", object{"0": object{"enabled": true, "name": "former", "domainId": "b", "description": nil}}),
		account("c", "synthetic-agent", "User", object{}), account("b", "synthetic-operator", "Admin", object{}),
	}
}

func backupReceipt(name string, age, expires time.Duration) (receipt, backup object) {
	receipt = object{"kind": "PodVolumeBackup", "metadata": object{"name": name + "-data", "namespace": "velero", "labels": object{"velero.io/pvc-uid": "serving-claim-uid"}, "ownerReferences": []any{object{"apiVersion": "velero.io/v1", "kind": "Backup", "name": name, "uid": name + "-uid", "controller": true}}},
		"spec":   object{"pod": object{"name": "private-mail-0", "namespace": "private-mail", "uid": "an-earlier-pod"}, "volume": "v2-data", "backupStorageLocation": "default", "uploaderType": "kopia"},
		"status": object{"phase": "Completed", "snapshotID": "0123456789abcdef0123456789abcdef", "completionTimestamp": time.Now().Add(-age).UTC().Format(time.RFC3339), "progress": object{"totalBytes": float64(10), "bytesDone": float64(10)}}}
	backup = object{"kind": "Backup", "metadata": object{"name": name, "namespace": "velero", "uid": name + "-uid"}, "status": object{"phase": "Completed", "expiration": time.Now().Add(expires).UTC().Format(time.RFC3339)}}
	return receipt, backup
}

type rehearsalFixture struct {
	driver  *recoveryDriver
	cluster *rehearsalCluster
	mail    *rehearsalMail
	// exits and logs are what the steps' Pods end with; a step without one keeps running.
	exits map[string]int
	logs  map[string]string
}

func newRehearsal(t *testing.T) *rehearsalFixture {
	t.Helper()
	source, _ := sourceMailboxFixture(t)
	mail := &rehearsalMail{sourceMailbox: source, users: map[string]bool{}, rules: 66, accounts: copiedAccountsFixture(), contents: map[string]string{}}
	for n, received := range []string{"2026-11-28T10:00:00Z", "2026-11-28T09:00:00Z", "2026-11-28T09:00:00Z"} {
		blob := fmt.Sprintf("blob%d", n)
		mail.mails = append(mail.mails, object{"id": fmt.Sprintf("mail%d", n), "blobId": blob, "threadId": "t", "mailboxIds": object{"a": true}, "keywords": object{"NotJunk": true}, "receivedAt": received, "size": float64(10 + n), "messageId": []any{blob}})
		mail.contents[blob] = "Subject: " + blob
	}
	client, err := newMailboxClient(mail.serve(t), "forward-only")
	if err != nil {
		t.Fatal(err)
	}
	d, serving := forwardSource(t, client)
	f := &rehearsalFixture{mail: mail, exits: map[string]int{"migrate": 0, "setup": 0, "retire": 0}, logs: map[string]string{"migrate": rehearsalMeasured, "setup": rehearsalReadback, "retire": "The old Email store is retired; the migrated one may be served.\n"}}
	f.cluster = &rehearsalCluster{t: t, objects: map[string]object{}, paths: map[string]string{}, log: func(pod string) string { return f.logs[pod] }}
	f.cluster.status = func(pod object) object {
		exit, ended := f.exits[text(child(pod, "metadata"), "name")]
		if !ended {
			return object{"phase": "Running"}
		}
		phase := "Succeeded"
		if exit != 0 {
			phase = "Failed"
		}
		return object{"phase": phase, "containerStatuses": []any{object{"state": object{"terminated": object{"exitCode": float64(exit)}}}}}
	}
	f.cluster.objects[cleanupKey("Pod", "private-mail", "private-mail-0")] = serving.objects["Pod"]
	f.cluster.objects[cleanupKey("PersistentVolumeClaim", "private-mail", servingClaim)] = serving.objects["PersistentVolumeClaim"]
	f.cluster.objects[cleanupKey("PersistentVolume", "", "serving-volume")] = serving.objects["PersistentVolume"]
	receipt, backup := backupReceipt("daily", 5*time.Hour, 20*time.Hour)
	f.cluster.objects["receipt"], f.cluster.objects[cleanupKey("Backup", "velero", "daily")] = receipt, backup
	pinned := candidatePin
	candidatePin = fixtureV1Image + "\n"
	t.Cleanup(func() { candidatePin = pinned })
	d.i, d.k = rehearsalInvocation(t), f.cluster
	f.driver = d
	return f
}

func (f *rehearsalFixture) run(ctx context.Context) (string, int) {
	var output bytes.Buffer
	rc := f.driver.runRehearsal(ctx, &output, func(ctx context.Context) (string, error) {
		var err error
		if f.driver.source, err = f.driver.readSource(ctx); err != nil {
			return "", err
		}
		f.driver.namespacePolicies, err = loadNamespacePolicies()
		return "", err
	})
	return output.String(), rc
}

// left is what still exists of the invocation.
func (f *rehearsalFixture) left() (left []string) {
	for key := range f.cluster.objects {
		if strings.Contains(key, f.driver.i.namespace) || strings.Contains(key, "pvc-") {
			left = append(left, key)
		}
	}
	return left
}

func TestRehearsalProvesTheMigratedCopyAndRemovesIt(t *testing.T) {
	f := newRehearsal(t)
	before := len(f.cluster.objects)
	// 1.2 says of every message whether it has an attachment.
	f.onServer(func() {
		for n, keyword := range []string{"$hasnoattachment", "$hasattachment", "$hasnoattachment"} {
			child(f.mail.mails[n], "keywords")[keyword] = true
			delete(child(f.mail.mails[n], "keywords"), "NotJunk")
			child(f.mail.mails[n], "keywords")["notjunk"] = true
		}
	})
	receipt, rc := f.run(t.Context())
	want := regexp.MustCompile(`^EMAIL_STORE_REHEARSAL=PASS stage=complete backup_age_minutes=(299|300) restore_seconds=[0-9]+ copy_seconds=65 source_mib=190 target_mib=210 target_peak_mib=340 copy_tmp_mib=40 copy_memory_mib=512 copy_held_mib=300 setup_seconds=[0-9]+ ready_seconds=[0-9]+ queued_reports=0 spam_rules_before=66 spam_rules_after=68 total_seconds=[0-9]+ cleanup=VERIFIED\n$`)
	if rc != 0 || !want.MatchString(receipt) {
		t.Fatalf("exit %d, receipt %q", rc, receipt)
	}
	if left := f.left(); len(left) != 0 || len(f.cluster.objects) != before || len(f.driver.refs) != 0 {
		t.Fatalf("the rehearsal left %v", left)
	}
	if !reflect.DeepEqual(f.mail.users, map[string]bool{companyMailbox + "%restore": true, "restore": true}) {
		t.Fatalf("the copy was read as another user: %v", f.mail.users)
	}
	if f.mail.box == nil || f.mail.message != nil {
		t.Fatal("the copy did not get exactly the diagnostic folder")
	}
	want2 := []string{"Pod/reader", "DataDownload/" + f.driver.i.namespace + "-download", "PersistentVolumeClaim/migrated", "Pod/migrate", "Secret/setup-inputs", "Pod/setup", "Pod/retire", "Pod/server"}
	if got := f.cluster.created[len(f.cluster.created)-len(want2):]; !slices.Equal(got, want2) {
		t.Fatalf("the steps ran as %v", got)
	}
}

func TestRehearsalLetsTheSetupDecideAfterAnUnsyncedMarker(t *testing.T) {
	for setup, want := range map[int]string{0: "PASS stage=complete", 3: "FAILED stage=setup"} {
		t.Run(want, func(t *testing.T) {
			f := newRehearsal(t)
			f.exits["migrate"], f.exits["setup"] = 4, setup
			receipt, _ := f.run(t.Context())
			if !strings.HasPrefix(receipt, "EMAIL_STORE_REHEARSAL="+want+" ") || !strings.Contains(receipt, " marker_unsynced=1 ") || !strings.HasSuffix(receipt, " cleanup=VERIFIED\n") || len(f.left()) != 0 {
				t.Fatal(receipt)
			}
		})
	}
	t.Run("unmeasured", func(t *testing.T) {
		f := newRehearsal(t)
		f.exits["migrate"], f.logs["migrate"] = 4, ""
		if receipt, _ := f.run(t.Context()); !strings.HasPrefix(receipt, "EMAIL_STORE_REHEARSAL=FAILED stage=migration ") {
			t.Fatal(receipt)
		}
	})
}

func TestRehearsalReportsAFailureAndRemovesTheCopies(t *testing.T) {
	const measured = "\nrehearsal seconds=3 source_mib=9 target_mib=1 peak_mib=1 tmp_mib=1 memory_mib=40 held_mib=9\n"
	for name, test := range map[string]struct {
		change      func(*rehearsalFixture)
		want, stage string
		rc          int
	}{
		"waiting message": {func(f *rehearsalFixture) {
			f.exits["migrate"], f.logs["migrate"] = 2, "Email store migration refused at its outbound queue. Both volumes are unchanged."+measured
		}, "REFUSED", "migration-outbound-queue", 3},
		"unknown loss": {func(f *rehearsalFixture) {
			f.exits["migrate"], f.logs["migrate"] = 2, "Not accepted: 2 warning dropped Email account unlisted\nEmail store migration refused at its report. Both volumes are unchanged."+measured
		}, "REFUSED", "migration-report", 3},
		"shell ended with 2": {func(f *rehearsalFixture) { f.exits["migrate"], f.logs["migrate"] = 2, "" }, "FAILED", "migration", 2},
		"failure with exit 2": {func(f *rehearsalFixture) {
			f.exits["migrate"], f.logs["migrate"] = 2, "Email store migration failed at its copy; x"
		}, "FAILED", "migration-copy", 2},
		"unread size": {func(f *rehearsalFixture) {
			f.logs["migrate"] = strings.Replace(rehearsalMeasured, "target_mib=210", "target_mib=0", 1)
		}, "FAILED", "migration", 2},
		"sampler ended": {func(f *rehearsalFixture) {
			f.logs["migrate"] = strings.Replace(rehearsalMeasured, "peak_mib=340", "peak_mib=0", 1)
			f.exits["setup"] = 3
		}, "FAILED", "setup", 2},
		"rules were new":     {func(f *rehearsalFixture) { f.mail.rules = rehearsalSpamRules }, "FAILED", "server-spam-rules", 2},
		"open before setup":  {func(f *rehearsalFixture) { f.openAt("Secret/setup-inputs") }, "FAILED", "setup-isolation", 2},
		"open before retire": {func(f *rehearsalFixture) { f.openAt("Pod/setup") }, "FAILED", "retire-isolation", 2},
		"open before server": {func(f *rehearsalFixture) { f.openAt("Pod/retire") }, "FAILED", "server-isolation", 2},
		"retirement refused": {func(f *rehearsalFixture) { f.exits["retire"] = 2 }, "FAILED", "retire", 2},
		"retirement silent":  {func(f *rehearsalFixture) { f.logs["retire"] = "" }, "FAILED", "retire", 2},
		"open while served":  {func(f *rehearsalFixture) { f.openAt("Pod/server") }, "FAILED", "server-storage-isolation", 2},
		"policy being deleted": {func(f *rehearsalFixture) {
			f.onServer(func() {
				child(f.cluster.objects[cleanupKey("CiliumNetworkPolicy", f.driver.i.namespace, "isolation")], "metadata")["deletionTimestamp"] = "x"
			})
		}, "FAILED", "server-storage-isolation", 2},
		"ingress while served": {func(f *rehearsalFixture) {
			f.onServer(func() {
				child(f.cluster.objects[cleanupKey("CiliumNetworkPolicy", f.driver.i.namespace, "isolation")], "spec")["ingress"] = []any{object{}}
			})
		}, "FAILED", "server-storage-isolation", 2},
		"copy failed": {func(f *rehearsalFixture) {
			f.exits["migrate"], f.logs["migrate"] = 3, "Email store migration failed at its copy; discard the new volume. The old one is unchanged."+measured
		}, "FAILED", "migration-copy", 2},
		"crashed":    {func(f *rehearsalFixture) { f.exits["migrate"], f.logs["migrate"] = 137, "" }, "FAILED", "migration", 2},
		"unmeasured": {func(f *rehearsalFixture) { f.logs["migrate"] = "ned@devantler.tech\n" }, "FAILED", "migration", 2},
		"unknown step": {func(f *rehearsalFixture) {
			f.exits["migrate"], f.logs["migrate"] = 2, "Email store migration refused at its secret thing. x"
		}, "FAILED", "migration", 2},
		"setup on another store": {func(f *rehearsalFixture) { f.exits["setup"], f.logs["setup"] = 3, "" }, "FAILED", "setup", 2},
		"setup without readback": {func(f *rehearsalFixture) { f.logs["setup"] = "" }, "FAILED", "setup", 2},
		"setup failed": {func(f *rehearsalFixture) {
			f.exits["setup"], f.logs["setup"] = 2, rehearsalReadback
		}, "FAILED", "setup", 2},
		"server stopped": {func(f *rehearsalFixture) { f.exits["server"] = 1 }, "FAILED", "server", 2},
		"waiting on 1.2": {func(f *rehearsalFixture) { f.mail.queued = []any{queuedMessage("authenticated", 0)} }, "FAILED", "server-queue", 2},
		"rules refused":  {func(f *rehearsalFixture) { f.mail.refuse = "x:Task/set" }, "FAILED", "server-spam-rules", 2},
		"reader stopped": {func(f *rehearsalFixture) { f.exits["reader"] = 1 }, "UNVERIFIED", "storage-proof", 2},
		"other accounts": {func(f *rehearsalFixture) { f.mail.accounts = f.mail.accounts[:2] }, "FAILED", "reader-accounts", 2},
		"marker refused": {func(f *rehearsalFixture) { f.mail.refuse = "Mailbox/set create" }, "FAILED", "reader-marker", 2},
		"lost a message": {func(f *rehearsalFixture) { f.onServer(func() { f.mail.messages-- }) }, "FAILED", "server-census-comparison", 2},
		"another store":  {func(f *rehearsalFixture) { f.onServer(func() { f.mail.box["name"] = "other" }) }, "FAILED", "server-marker", 2},
		"other flags":    {func(f *rehearsalFixture) { f.onServer(func() { f.mail.mails[2]["keywords"] = object{"$seen": true} }) }, "FAILED", "server-contents-differ", 2},
		"other thread":   {func(f *rehearsalFixture) { f.onServer(func() { f.mail.mails[1]["threadId"] = "u" }) }, "FAILED", "server-contents-differ", 2},
		"other bytes":    {func(f *rehearsalFixture) { f.onServer(func() { f.mail.contents["blob2"] = "x" }) }, "FAILED", "server-contents-differ", 2},
		"no bytes":       {func(f *rehearsalFixture) { f.mail.contents = nil }, "FAILED", "reader-contents-read-download-shape", 2},
		"no message":     {func(f *rehearsalFixture) { f.mail.mails = nil }, "FAILED", "reader-contents-read-get-shape", 2},
		"message gone":   {func(f *rehearsalFixture) { f.onServer(func() { f.mail.mails = f.mail.mails[:2] }) }, "FAILED", "server-contents-differ", 2},
	} {
		t.Run(name, func(t *testing.T) {
			f := newRehearsal(t)
			test.change(f)
			receipt, rc := f.run(t.Context())
			if rc != test.rc || !strings.HasPrefix(receipt, "EMAIL_STORE_REHEARSAL="+test.want+" stage="+test.stage+" ") || !strings.HasSuffix(receipt, " cleanup=VERIFIED\n") {
				t.Fatalf("exit %d, receipt %q", rc, receipt)
			}
			if left := f.left(); len(left) != 0 || strings.Count(receipt, "\n") != 1 || strings.Contains(receipt, "@") || strings.Contains(receipt, "secret") || strings.Contains(receipt, "spam_rules_after") != strings.HasPrefix(test.stage, "server-storage") ||
				strings.Contains(receipt, "refused_rows=warning.dropped.Email.account.unlisted:2 ") != (name == "unknown loss") {
				t.Fatalf("left %v, receipt %q", left, receipt)
			}
		})
	}
}

// onServer changes the store between the reader's reading and the server's.
func (f *rehearsalFixture) onServer(change func()) {
	status, done := f.cluster.status, false
	f.cluster.status = func(pod object) object {
		if text(child(pod, "metadata"), "name") == "server" && !done {
			done = true
			change()
		}
		return status(pod)
	}
}

// openAt removes the egress deny after an object was created.
func (f *rehearsalFixture) openAt(created string) {
	f.cluster.onCreate = func(name string) {
		if name == created {
			delete(child(f.cluster.objects[cleanupKey("CiliumNetworkPolicy", f.driver.i.namespace, "isolation")], "spec"), "egressDeny")
		}
	}
}

// cancelAt ends the run while a step is waited for.
func (f *rehearsalFixture) cancelAt(pod string, cancel context.CancelFunc) {
	status := f.cluster.status
	f.cluster.status = func(o object) object {
		if text(child(o, "metadata"), "name") == pod {
			cancel()
		}
		return status(o)
	}
}

// A reference that cleanup does not know must not pass as removed.
func TestRehearsalCleanupLeavesNoReference(t *testing.T) {
	f := newRehearsal(t)
	f.cluster.onDelete = func(o object) {
		if text(o, "kind") == "Namespace" {
			f.driver.refs["later"] = ownedReference{kind: "Pod", name: "later"}
		}
	}
	if receipt, _ := f.run(t.Context()); !strings.HasPrefix(receipt, "EMAIL_STORE_REHEARSAL=UNVERIFIED stage=cleanup ") || !strings.HasSuffix(receipt, " cleanup=RETAINED\n") {
		t.Fatal(receipt)
	}
}

// The script runs as it is, with stand-ins for the migration and for df.
func TestRehearsalMeasuringNeverChangesTheMigrationsExit(t *testing.T) {
	for name, test := range map[string]struct {
		df, migrate, kill, mv string
		sizes                 string
	}{
		"measured":         {df: "echo head; case $2 in /tmp) echo dev 9 5 ;; *) echo dev 9 7 ;; esac", migrate: "sleep 2", sizes: "source_mib=7 target_mib=7 peak_mib=7 tmp_mib=5 "},
		"df fails":         {df: "exit 1", migrate: "sleep 1", sizes: "source_mib=0 target_mib=0 peak_mib=0 tmp_mib=0"},
		"df prints words":  {df: "echo head; echo dev 9 many 1", migrate: "sleep 1", sizes: "source_mib=0 target_mib=0 peak_mib=0 tmp_mib=0"},
		"sampler dies":     {df: "echo head; echo dev 9 7 1 1% /x", migrate: "sleep 1; kill -9 $(cat DIR/sampler); sleep 1", kill: "echo $sampler >DIR/sampler\n", sizes: "source_mib=7 target_mib=7 peak_mib=7 tmp_mib=7"},
		"nothing to write": {df: "echo head; echo dev 9 7 1 1% /x", migrate: "chmod 500 DIR/tmp; sleep 1", sizes: "source_mib=7 target_mib=7 peak_mib="},
		"no sample":        {df: "echo head; echo dev 9 7 1 1% /x", mv: "exit 1", migrate: "kill -9 $(cat DIR/sampler)", kill: "echo $sampler >DIR/sampler\n", sizes: "source_mib=7 target_mib=7 peak_mib=0 tmp_mib=0"},
	} {
		for _, exit := range []int{0, 2, 3, 4} {
			t.Run(fmt.Sprintf("%s/%d", name, exit), func(t *testing.T) {
				t.Parallel()
				dir := t.TempDir()
				err := os.Mkdir(filepath.Join(dir, "tmp"), 0o700)
				err = errors.Join(err, os.WriteFile(filepath.Join(dir, "stat"), []byte("anon 1048576\nfile 1073741824\nshmem 2097152\nslab_reclaimable 1073741824\nslab_unreclaimable 4194304\nsock 1073741824\n"), 0o600))
				for file, body := range map[string]string{"df": test.df, "migrate": test.migrate + "\necho ran\nexit " + fmt.Sprint(exit)} {
					err = errors.Join(err, os.WriteFile(filepath.Join(dir, file), []byte("#!/bin/sh\n"+strings.ReplaceAll(body, "DIR", dir)+"\n"), 0o700)) // #nosec G306 -- an executable stand-in.
				}
				// A rename that the killed sampler had begun still ends, after any removal of
				// what it made. So the sampler that leaves no sample can make none.
				if test.mv != "" {
					err = errors.Join(err, os.WriteFile(filepath.Join(dir, "mv"), []byte("#!/bin/sh\n"+test.mv+"\n"), 0o700)) // #nosec G306 -- an executable stand-in.
				}
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(filepath.Join(dir, "tmp"), 0o700) }) // #nosec G302 -- a directory.
				script := strings.NewReplacer("/usr/local/bin/private-mail-bootstrap", filepath.Join(dir, "migrate"), "/tmp/peak", filepath.Join(dir, "tmp/peak"), "/sys/fs/cgroup/memory.stat", filepath.Join(dir, "stat"), "sampler=$!\n", "sampler=$!\n"+strings.ReplaceAll(test.kill, "DIR", dir)).Replace(migrateScript)
				command := exec.CommandContext(t.Context(), "/bin/sh", "-euc", script) // #nosec G204 -- the script under test.
				command.Env = []string{"PATH=" + dir + ":/usr/bin:/bin"}
				var output bytes.Buffer
				command.Stdout = &output
				_ = command.Run()
				if got := command.ProcessState.ExitCode(); got != exit || !strings.Contains(output.String(), "ran\n") || !strings.Contains(output.String(), test.sizes) || migrateMeasure.FindString(output.String()) == "" ||
					name == "measured" && !strings.HasSuffix(output.String(), " held_mib=7\n") {
					t.Fatalf("ended with %d: %s", got, output.String())
				}
			})
		}
	}
}

// Only a rehearsal reads its server, and Cilium's endpoints of its own steps are known.
func TestRehearsalServerAndEndpointsAreItsOwn(t *testing.T) {
	for name, i := range map[string]invocation{"proof": resourceTestInvocation(t), "rehearsal": rehearsalInvocation(t)} {
		c := &rehearsalCluster{t: t, objects: map[string]object{}}
		d := &recoveryDriver{i: i, k: c, image: fixtureImage, candidate: fixtureV1Image, refs: map[string]ownedReference{}, created: map[string]bool{"server-uid": true}}
		for _, target := range [][2]string{{i.namespace, "server"}, {"private-mail", "server"}, {i.namespace, "migrate"}} {
			want := "forward-scope"
			if name == "rehearsal" && target == [2]string{i.namespace, "server"} {
				want = "forward-reader"
			}
			if _, _, err := d.forward(t.Context(), target[0], target[1], "server-uid"); err == nil || err.Error() != want {
				t.Errorf("%s forwards to %v: %v", name, target, err)
			}
		}
		for _, owner := range []object{{"apiVersion": "v1", "kind": "Pod", "name": "server", "uid": "server-uid"}, {"apiVersion": "v1", "kind": "Pod", "name": "setup", "uid": "server-uid"}, {"apiVersion": "v1", "kind": "Pod", "name": "server", "uid": "other"}} {
			c.objects[cleanupKey("ciliumendpoints.cilium.io", i.namespace, "server")] = object{"apiVersion": "cilium.io/v2", "kind": "CiliumEndpoint", "metadata": object{"name": "server", "namespace": i.namespace, "uid": "e", "ownerReferences": []any{owner}}}
			accepted, err := d.readerEndpoint(t.Context(), namespaceinventory.Binding{Name: "server", Namespace: i.namespace, UID: "e"})
			if want := name == "rehearsal" && owner["name"] == "server" && owner["uid"] == "server-uid"; err != nil || accepted != want {
				t.Errorf("%s accepts the endpoint of %v: %t %v", name, owner, accepted, err)
			}
		}
	}
}

func TestRehearsalKeepsWhatItCannotIdentify(t *testing.T) {
	for _, kind := range []string{"Namespace", "PersistentVolumeClaim", "DataDownload"} {
		t.Run(kind, func(t *testing.T) {
			f := newRehearsal(t)
			f.cluster.lost = kind
			if receipt, rc := f.run(t.Context()); rc != 2 || !strings.HasPrefix(receipt, "EMAIL_STORE_REHEARSAL=UNVERIFIED stage=") || !strings.HasSuffix(receipt, " cleanup=RETAINED\n") {
				t.Fatalf("exit %d, receipt %q", rc, receipt)
			}
		})
	}
	for name, change := range map[string]func(*rehearsalFixture, context.CancelFunc){
		"replaced storage": func(f *rehearsalFixture, _ context.CancelFunc) {
			f.onServer(func() {
				child(f.cluster.objects[cleanupKey("PersistentVolume", "", "pvc-migrated")], "metadata")["uid"] = "replaced"
			})
		},
		"storage of another claim": func(f *rehearsalFixture, _ context.CancelFunc) {
			f.onServer(func() {
				child(child(f.cluster.objects[cleanupKey("PersistentVolume", "", "pvc-migrated")], "spec"), "claimRef")["name"] = "data"
			})
		},
		"storage without encryption": func(f *rehearsalFixture, _ context.CancelFunc) {
			status := f.cluster.status
			f.cluster.status = func(pod object) object {
				if text(child(pod, "metadata"), "name") == "migrate" {
					child(f.cluster.objects[cleanupKey("volumes.longhorn.io", "longhorn-system", "pvc-migrated")], "spec")["encrypted"] = false
				}
				return status(pod)
			}
		},
		"storage that comes back": func(f *rehearsalFixture, _ context.CancelFunc) {
			f.cluster.onDelete = func(o object) {
				if text(o, "kind") == "DataDownload" {
					f.cluster.objects[cleanupKey("volumes.longhorn.io", "longhorn-system", "pvc-migrated")] = object{"metadata": object{"uid": "volume-migrated"}}
				}
			}
		},
		"storage that was never bound": func(f *rehearsalFixture, cancel context.CancelFunc) {
			f.cluster.unscheduled = true
			delete(f.exits, "migrate")
			f.cancelAt("migrate", cancel)
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newRehearsal(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			change(f, cancel)
			if receipt, rc := f.run(ctx); rc != 2 || !strings.HasSuffix(receipt, " cleanup=RETAINED\n") || strings.Contains(receipt, "PASS") || len(f.left()) == 0 ||
				name == "storage without encryption" && !strings.HasPrefix(receipt, "EMAIL_STORE_REHEARSAL=FAILED stage=migration ") {
				t.Fatalf("exit %d, receipt %q", rc, receipt)
			}
			if _, kept := f.cluster.objects[cleanupKey("Secret", f.driver.i.namespace, "storage-key")]; !kept {
				t.Fatal("the key of storage that is left was removed")
			}
		})
	}
	t.Run("a refusal with a foreign object", func(t *testing.T) {
		f := newRehearsal(t)
		f.exits["migrate"], f.logs["migrate"] = 2, "Email store migration refused at its outbound queue. x"
		f.cluster.onDelete = func(object) {
			f.cluster.objects["foreign"] = object{"kind": "Secret", "metadata": object{"name": "foreign", "namespace": f.driver.i.namespace, "uid": "foreign"}}
		}
		if receipt, rc := f.run(t.Context()); rc != 2 || !strings.HasPrefix(receipt, "EMAIL_STORE_REHEARSAL=REFUSED ") || !strings.HasSuffix(receipt, " cleanup=RETAINED\n") {
			t.Fatalf("exit %d, receipt %q", rc, receipt)
		}
	})
	t.Run("a step that hangs", func(t *testing.T) {
		f := newRehearsal(t)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		delete(f.exits, "migrate")
		f.cancelAt("migrate", cancel)
		if receipt, rc := f.run(ctx); rc != 2 || !strings.HasPrefix(receipt, "EMAIL_STORE_REHEARSAL=FAILED stage=migration ") || !strings.HasSuffix(receipt, " cleanup=VERIFIED\n") || len(f.left()) != 0 {
			t.Fatalf("exit %d, receipt %q, left %v", rc, receipt, f.left())
		}
	})
	// The answer of a migration whose copies could not all be removed is not a pass.
	t.Run("foreign object", func(t *testing.T) {
		f := newRehearsal(t)
		f.onServer(func() {
			f.cluster.objects["foreign"] = object{"kind": "Secret", "metadata": object{"name": "foreign", "namespace": f.driver.i.namespace, "uid": "foreign"}}
		})
		if receipt, rc := f.run(t.Context()); rc != 2 || !strings.HasPrefix(receipt, "EMAIL_STORE_REHEARSAL=UNVERIFIED stage=cleanup ") || !strings.HasSuffix(receipt, " cleanup=RETAINED\n") || len(f.left()) == 0 {
			t.Fatalf("exit %d, receipt %q", rc, receipt)
		}
	})
}

func TestRehearsalDoesNotStartWithoutItsInputs(t *testing.T) {
	pin := func(value string) func(*rehearsalFixture) { return func(*rehearsalFixture) { candidatePin = value } }
	for name, change := range map[string]func(*rehearsalFixture){
		"candidate-image/unset": pin(""),
		"candidate-image/old":   pin(fixtureImage),
		"candidate-image/tag":   pin(strings.Replace(fixtureV1Image, "@", ":v1@", 1)),
		"candidate-image/lines": pin(fixtureV1Image + "\n\n"),
		"candidate-image/other": pin("ghcr.io/example/x-candidate@sha256:" + strings.Repeat("1", 64)),
		"backup-selection/none": func(f *rehearsalFixture) { delete(f.cluster.objects, "receipt") },
		"serving-source/changed": func(f *rehearsalFixture) {
			delete(f.cluster.objects, cleanupKey("PersistentVolume", "", "serving-volume"))
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newRehearsal(t)
			change(f)
			stage, _, _ := strings.Cut(name, "/")
			if stage == "serving-source" {
				f.driver.stage = stage
			}
			if receipt, rc := f.run(t.Context()); rc != 2 || receipt != "EMAIL_STORE_REHEARSAL=UNVERIFIED stage="+stage+" cleanup=NOT_STARTED\n" || len(f.cluster.created) != 0 {
				t.Fatalf("exit %d, receipt %q, created %v", rc, receipt, f.cluster.created)
			}
		})
	}
}

func TestRehearsalRestoresOnlyTheNewestCompleteReceipt(t *testing.T) {
	for name, change := range map[string]func(receipt, backup object){
		"": nil,
		"old": func(r, _ object) {
			child(r, "status")["completionTimestamp"] = time.Now().Add(-37 * time.Hour).UTC().Format(time.RFC3339)
		},
		"future": func(r, _ object) {
			child(r, "status")["completionTimestamp"] = time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
		},
		"claim":      func(r, _ object) { child(child(r, "metadata"), "labels")["velero.io/pvc-uid"] = "other" },
		"pod":        func(r, _ object) { child(child(r, "spec"), "pod")["name"] = "other" },
		"namespace":  func(r, _ object) { child(child(r, "spec"), "pod")["namespace"] = "other" },
		"volume":     func(r, _ object) { child(r, "spec")["volume"] = "tmp" },
		"location":   func(r, _ object) { child(r, "spec")["backupStorageLocation"] = "other" },
		"uploader":   func(r, _ object) { child(r, "spec")["uploaderType"] = "other" },
		"phase":      func(r, _ object) { child(r, "status")["phase"] = "InProgress" },
		"snapshot":   func(r, _ object) { child(r, "status")["snapshotID"] = "../x" },
		"incomplete": func(r, _ object) { child(child(r, "status"), "progress")["bytesDone"] = float64(9) },
		"empty": func(r, _ object) {
			child(r, "status")["progress"] = object{"bytesDone": float64(0), "totalBytes": float64(0)}
		},
		"deleted":      func(r, _ object) { child(r, "metadata")["deletionTimestamp"] = "x" },
		"owner":        func(r, _ object) { items(child(r, "metadata"), "ownerReferences")[0]["uid"] = "other" },
		"uncontrolled": func(r, _ object) { delete(items(child(r, "metadata"), "ownerReferences")[0], "controller") },
		"backup expiring": func(_, b object) {
			child(b, "status")["expiration"] = time.Now().Add(30 * time.Minute).UTC().Format(time.RFC3339)
		},
		"backup failed":   func(_, b object) { child(b, "status")["phase"] = "Failed" },
		"backup deleting": func(_, b object) { child(b, "metadata")["deletionTimestamp"] = "x" },
	} {
		t.Run(name, func(t *testing.T) {
			c := &rehearsalCluster{t: t, objects: map[string]object{}}
			older, olderBackup := backupReceipt("older", 30*time.Hour, 20*time.Hour)
			child(older, "status")["snapshotID"] = strings.Repeat("a", 32)
			newest, backup := backupReceipt("newest", time.Hour, 20*time.Hour)
			if change != nil {
				change(newest, backup)
				delete(olderBackup, "kind")
				older = object{}
			}
			c.objects = map[string]object{"r1": older, "r2": newest, cleanupKey("Backup", "velero", "older"): olderBackup, cleanupKey("Backup", "velero", "newest"): backup}
			d := &recoveryDriver{k: c, i: rehearsalInvocation(t), source: sourceIdentity{claimUID: "serving-claim-uid", volume: servingVolume}}
			snapshot, _, err := d.newestBackup(t.Context())
			// The server lists in any order.
			for n := 0; change == nil && err == nil && snapshot == "0123456789abcdef0123456789abcdef" && n < 30; n++ {
				snapshot, _, err = d.newestBackup(t.Context())
			}
			if change == nil && (err != nil || snapshot != "0123456789abcdef0123456789abcdef") || change != nil && err == nil {
				t.Fatalf("selected %q: %v", snapshot, err)
			}
		})
	}
}

// The rehearsal adds only its own objects, and cannot make a backup. Every other mode
// keeps its scope.
func TestRehearsalScope(t *testing.T) {
	i := rehearsalInvocation(t)
	proof := resourceTestInvocation(t)
	for _, ref := range [][3]string{{"Pod", i.namespace, "migrate"}, {"Pod", i.namespace, "setup"}, {"Pod", i.namespace, "server"}, {"PersistentVolumeClaim", i.namespace, migratedClaim}, {"Secret", i.namespace, setupInputs}} {
		if !i.permitsMutation(ref[0], ref[1], ref[2]) || proof.permitsMutation(ref[0], ref[1], ref[2]) {
			t.Fatalf("%v is not the rehearsal's alone", ref)
		}
	}
	for _, ref := range [][3]string{{"Backup", "velero", i.namespace + "-backup"}, {"Pod", "private-mail", "server"}, {"Pod", "private-mail", "private-mail-0"}, {"PersistentVolumeClaim", "private-mail", migratedClaim}, {"PersistentVolumeClaim", "private-mail", servingClaim}, {"Pod", i.namespace, "other"}, {"Secret", i.namespace, "other"}, {"Service", i.namespace, "server"}} {
		if i.permitsMutation(ref[0], ref[1], ref[2]) {
			t.Fatalf("the rehearsal can change %v", ref)
		}
	}
}

func TestRehearsalStepsAreIsolatedAndReadTheCopyOnly(t *testing.T) {
	i := rehearsalInvocation(t)
	reader := child(recoveryReader(i, fixtureV1Image), "spec")
	for name, pod := range map[string]object{"migrate": rehearsalMigrate(i, fixtureV1Image), "setup": rehearsalSetup(i, fixtureV1Image), "retire": rehearsalRetire(i, fixtureV1Image), "server": rehearsalServer(i, fixtureV1Image)} {
		spec := child(pod, "spec")
		containers := items(spec, "containers")
		if text(child(pod, "metadata"), "name") != name || len(containers) != 1 || text(containers[0], "image") != fixtureV1Image || spec["automountServiceAccountToken"] != false || spec["restartPolicy"] != "Never" ||
			!reflect.DeepEqual(spec["securityContext"], reader["securityContext"]) || !reflect.DeepEqual(containers[0]["securityContext"], items(reader, "containers")[0]["securityContext"]) {
			t.Fatalf("%s is not the isolated step", name)
		}
		for _, volume := range items(spec, "volumes") {
			claim := text(child(volume, "persistentVolumeClaim"), "claimName")
			if claim == "data" && name != "migrate" && name != "retire" || claim != "" && claim != "data" && claim != migratedClaim {
				t.Fatalf("%s mounts %s", name, claim)
			}
			if secret := text(child(volume, "secret"), "secretName"); secret != "" && (name != "setup" || secret != setupInputs) {
				t.Fatalf("%s mounts the secret %s", name, secret)
			}
		}
		env, _ := json.Marshal(containers[0]["env"])
		if name != "server" && string(env) != "null" || strings.Contains(string(env), "STALWART_RECOVERY_MODE") || name == "server" && !strings.Contains(string(env), "test-authentication") {
			t.Fatalf("%s runs with %s", name, env)
		}
		data, _ := json.Marshal(pod)
		var observed object
		if json.Unmarshal(data, &observed) != nil || !admittedRecoveryObject(pod, observed) {
			t.Fatalf("%s is not admitted as it was made", name)
		}
	}
	spec := child(rehearsalMigrate(i, fixtureV1Image), "spec")
	migrate, volumes := items(spec, "containers")[0], items(spec, "volumes")
	if mount := items(migrate, "volumeMounts")[0]; text(mount, "mountPath") != "/var/lib/stalwart-v2" || mount["readOnly"] != true {
		t.Fatal("the migration can write to the restored copy")
	}
	if text(child(child(migrate, "resources"), "limits"), "memory") != "2Gi" || fmt.Sprint(child(volumes[len(volumes)-1], "emptyDir")) != "map[medium:Memory sizeLimit:256Mi]" || text(child(child(child(migratedStorage(i), "spec"), "resources"), "requests"), "storage") != "4Gi" {
		t.Fatal("the migration lacks its memory or its volume")
	}
	if fmt.Sprint(items(child(rehearsalServer(i, fixtureV1Image), "spec"), "containers")[0]["command"]) != fmt.Sprint(readerCommand(fixtureV1Image)) {
		t.Fatal("the server does not check the store's generation")
	}
}

// A step that the migration names and this list does not would be reported without it.
func TestRehearsalKnowsEveryStepOfTheMigration(t *testing.T) {
	source, err := os.ReadFile("../private-mail-config/migrate.go")
	if err != nil {
		t.Fatal(err)
	}
	steps := []string{}
	for _, step := range regexp.MustCompile(`failed\("([^"]*)"\)`).FindAllStringSubmatch(string(source), -1) {
		steps = append(steps, step[1])
		if migrateRefusal.FindStringSubmatch("Email store migration refused at its "+step[1]+". x") == nil {
			t.Errorf("the step %q is not recognized", step[1])
		}
	}
	slices.Sort(steps)
	known := slices.Sorted(slices.Values(migrateSteps))
	if steps = slices.Compact(steps); !slices.Equal(steps, known) || strings.Count(string(source), "failed(") != strings.Count(string(source), `failed("`) {
		t.Errorf("the migration names %v, this list %v", steps, known)
	}
	for status, meaning := range map[string]string{"2": "refused", "3": "failed", "4": "migrated and verified, but its marker"} {
		if !regexp.MustCompile(`(?s)Email store migration `+meaning+`[^\n]*, `+status+`\n`).Match(source) && !regexp.MustCompile(`Email store `+meaning+`[^\n]*, `+status+`\n`).Match(source) {
			t.Errorf("the migration does not end with %s when it %s", status, meaning)
		}
	}
}

func TestRehearsalReportsRefusedRowsInReviewedWordsOnly(t *testing.T) {
	t.Chdir("../..")
	log := "Not accepted: 2 warning dropped Email account unlisted\nNot accepted: 1 warning dropped ned account unlisted\nNot accepted: 1 warning dropped Email account\n" +
		"Not accepted: 3 warning dropped a@example.test account value\nx Not accepted: 4 warning dropped Email account value\nNot accepted: 1 error failed other global merge\nEmail store migration refused at its report. x"
	if got := refusedRows(log); got != "warning.dropped.Email.account.unlisted:2,error.failed.other.global.merge:1" {
		t.Fatal(got)
	}
}

// The historical rehearsal uses the serving overlay's wiring with its own
// reviewed runtime and local authentication.
func TestRehearsalRunsTheOverlaysActivation(t *testing.T) {
	i := rehearsalInvocation(t)
	output, err := exec.CommandContext(t.Context(), "kubectl", "kustomize", "../../k8s/providers/hetzner/infrastructure/stalwart").Output()
	if err != nil {
		t.Fatal(err)
	}
	var overlay, servers []object
	for decoder := yaml.NewDecoder(bytes.NewReader([]byte(strings.ReplaceAll(string(output), "${domain}", "platform.devantler.tech")))); ; {
		var o object
		if decoder.Decode(&o) != nil {
			break
		}
		if o["kind"] == "StatefulSet" {
			data, _ := json.Marshal(child(child(child(o, "spec"), "template"), "spec")["initContainers"])
			if json.Unmarshal(data, &overlay) != nil {
				t.Fatal("the overlay cannot be read")
			}
			if data, _ = json.Marshal(child(child(child(o, "spec"), "template"), "spec")["containers"]); json.Unmarshal(data, &servers) != nil {
				t.Fatal("the overlay cannot be read")
			}
		}
	}
	names := map[string]string{"data": "v2-data", migratedClaim: "data-1x"}
	// The migration and the retirement are done and gone from production.
	steps := []object{rehearsalSetup(i, fixtureV1Image)}
	if len(overlay) != len(steps) {
		t.Fatalf("the overlay has %d steps before its server", len(overlay))
	}
	volumes := func(container object) map[string]string {
		found := map[string]string{}
		for _, mount := range items(container, "volumeMounts") {
			name := text(mount, "name")
			if renamed := names[name]; renamed != "" {
				name = renamed
			}
			if name == "v2-data" || name == "data-1x" {
				found[text(mount, "mountPath")] = fmt.Sprint(name, mount["readOnly"] == true, mount["subPath"])
			}
		}
		return found
	}
	for n, pod := range steps {
		step := items(child(pod, "spec"), "containers")[0]
		command, _ := step["command"].([]any)
		const bootstrap = "/usr/local/bin/private-mail-bootstrap"
		declared, _ := overlay[n]["command"].([]any)
		// Production may enroll the booking credential after reading its private
		// selectors. Recovery calls the same bootstrap directly on the restored copy.
		if len(declared) != 5 || !slices.Equal(declared[:3], []any{"/usr/bin/sh", "-eu", "-c"}) ||
			declared[4] != "configure-private-mail" ||
			!strings.HasSuffix(strings.TrimSpace(fmt.Sprint(declared[3])), `exec `+bootstrap+` bootstrap "$@"`) {
			t.Fatal("the serving overlay must forward its arguments to the reviewed mail bootstrap")
		}
		arguments, _ := overlay[n]["args"].([]any)
		// The independent rehearsal uses local authentication without Dex.
		issuer := slices.Index(arguments, any("--oidc-issuer=https://dex.platform.devantler.tech"))
		if issuer < 0 {
			t.Fatal("the serving overlay must declare the reviewed Dex issuer")
		}
		localArgs := slices.Delete(slices.Clone(arguments), issuer, issuer+1)
		runtime := slices.Index(localArgs, any("--runtime-version="+recoveryV1Runtime))
		if runtime < 0 {
			t.Fatal("the serving overlay must select the current recovery runtime")
		}
		localArgs[runtime] = "--runtime-version=" + rehearsalRuntime
		if slices.ContainsFunc(localArgs, func(argument any) bool {
			value, _ := argument.(string)
			return value == "--portal-booking-availability" || strings.HasPrefix(value, "--portal-booking-enrollment-dir")
		}) {
			t.Fatal("the recovery rehearsal must not enroll a production booking credential")
		}
		if expected := append([]any{bootstrap, "bootstrap"}, localArgs...); !slices.Equal(command, expected) {
			t.Error("the rehearsal must run the shared mail bootstrap arguments with its historical runtime and local authentication")
		}
		if got, want := volumes(step), volumes(overlay[n]); !reflect.DeepEqual(got, want) {
			t.Errorf("step %d sees %v, and production %v", n, got, want)
		}
		if got, want := child(step, "resources"), child(overlay[n], "resources"); !reflect.DeepEqual(got, want) {
			t.Errorf("step %d has %v, and production %v", n, got, want)
		}
	}
	if got, want := child(items(child(rehearsalServer(i, fixtureV1Image), "spec"), "containers")[0], "resources"), child(servers[0], "resources"); text(servers[0], "name") != "private-mail" || !reflect.DeepEqual(got, want) {
		t.Errorf("the server has %v, and production %v", got, want)
	}
	if line := strings.TrimSpace(fmt.Sprintln(append([]any{"/usr/local/bin/private-mail-bootstrap", "migrate"}, migrateArguments...)...)); !strings.Contains(migrateScript, line+" ||") {
		t.Errorf("the migration does not run %s", line)
	}
	// Nothing but the arguments selects the version, as in production.
	secret, err := setupSecret(i, mailAccounts{})
	if err != nil || strings.Contains(text(child(secret, "stringData"), "settings.json"), "runtimeVersion") {
		t.Error("the rehearsal's settings select the version")
	}
}

func TestRehearsalTakesTheDeclaredNamesFromTheCopy(t *testing.T) {
	domains := []object{{"id": "b", "name": "devantler.tech"}}
	accounts := func() []object { return items(object{"list": copiedAccountsFixture()}, "list") }
	found, err := declaredAccounts(accounts(), domains)
	if err != nil || !reflect.DeepEqual(found, mailAccounts{domain: "devantler.tech", maintainer: "ned", agent: "synthetic-agent", administrator: "synthetic-operator", aliases: []string{"former@devantler.tech"}}) {
		t.Fatalf("%+v: %v", found, err)
	}
	for name, change := range map[string]func([]object) []object{
		"fewer":         func(a []object) []object { return a[:2] },
		"more":          func(a []object) []object { return append(a, a[1]) },
		"no mailbox":    func(a []object) []object { a[0]["name"] = "other"; return a },
		"two admins":    func(a []object) []object { child(a[1], "roles")["@type"] = "Admin"; return a },
		"admin mailbox": func(a []object) []object { child(a[0], "roles")["@type"] = "Admin"; return a },
		"group":         func(a []object) []object { a[1]["@type"] = "Group"; return a },
		"domain":        func(a []object) []object { a[1]["domainId"] = "c"; return a },
		"alias": func(a []object) []object {
			child(a[1], "aliases")["0"] = object{"name": "x", "domainId": "b"}
			return a
		},
		"alias domain": func(a []object) []object { child(child(a[0], "aliases"), "0")["domainId"] = "c"; return a },
	} {
		if _, err := declaredAccounts(change(accounts()), domains); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	if _, err := declaredAccounts(accounts(), []object{{"id": "b", "name": "example.test"}}); err == nil {
		t.Error("another domain was accepted")
	}
}

func TestRehearsalAcceptsOnlyTheManagedBookingAccount(t *testing.T) {
	domains := []object{{"id": "b", "name": "devantler.tech"}}
	accounts := func() []object { return items(object{"list": copiedAccountsFixture()}, "list") }
	booking := func() object {
		return object{
			"id": "e", "name": "portal-booking", "@type": "User", "domainId": "b",
			"description": "Managed portal appointment calendar service", "roles": object{"@type": "User"},
			"aliases": object{},
		}
	}
	want, err := declaredAccounts(accounts(), domains)
	if err != nil {
		t.Fatal(err)
	}
	got, err := declaredAccounts(append(accounts(), booking()), domains)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("the managed booking account changed the recovered mailbox identities: %v", err)
	}

	for name, changed := range map[string]func(object){
		"unmanaged lookalike": func(entry object) { entry["description"] = "Other account" },
		"case variant":        func(entry object) { entry["name"] = "PORTAL-BOOKING" },
		"different domain":    func(entry object) { entry["domainId"] = "foreign" },
		"administrator":       func(entry object) { entry["roles"] = object{"@type": "Admin"} },
		"unrecognized type":   func(entry object) { entry["@type"] = "Group" },
		"receiving alias":     func(entry object) { entry["aliases"] = object{"0": object{"name": "unexpected"}} },
	} {
		t.Run(name, func(t *testing.T) {
			entry := booking()
			changed(entry)
			if _, err := declaredAccounts(append(accounts(), entry), domains); err == nil {
				t.Fatal("an unexpected account was accepted")
			}
		})
	}
	if _, err := declaredAccounts(append(accounts()[:2], booking()), domains); err == nil {
		t.Fatal("the booking account replaced a required mailbox identity")
	}
	if _, err := declaredAccounts(append(accounts(), booking(), booking()), domains); err == nil {
		t.Fatal("duplicate booking accounts were accepted")
	}
}

// Each guard of the workflow is run as it is written.
func TestRehearsalPreservesTheAgentAlias(t *testing.T) {
	for _, enabledField := range []string{"enable", "enabled"} {
		t.Run(enabledField, func(t *testing.T) {
			domains := []object{{"id": "b", "name": "devantler.tech"}}
			accounts := items(object{"list": copiedAccountsFixture()}, "list")
			alias := object{enabledField: true, "name": "agents", "domainId": "b", "description": nil}
			child(accounts[1], "aliases")["0"] = alias
			copied, err := declaredAccounts(accounts, domains)
			if err != nil {
				t.Fatalf("restored agent alias was refused: %v", err)
			}
			inputs, err := setupSecret(rehearsalInvocation(t), copied)
			if err != nil {
				t.Fatal(err)
			}
			var settings struct {
				Agent        string   `json:"agent"`
				AgentAliases []string `json:"agentAliases"`
			}
			err = json.Unmarshal([]byte(text(child(inputs, "stringData"), "settings.json")), &settings)
			if err != nil || settings.Agent != "synthetic-agent" || !reflect.DeepEqual(settings.AgentAliases, []string{"agents"}) {
				t.Fatal("the recovery settings lost the alias or changed the agent's identity")
			}
			alias[enabledField] = false
			if _, err := declaredAccounts(accounts, domains); err == nil {
				t.Fatal("the rehearsal would re-enable a disabled agent alias")
			}
			alias[enabledField] = true
			alias["domainId"] = "foreign"
			if _, err := declaredAccounts(accounts, domains); err == nil {
				t.Fatal("the rehearsal accepted an alias on another domain")
			}
		})
	}
}

func TestRehearsalWorkflowGuards(t *testing.T) {
	raw, err := os.ReadFile("../../.github/workflows/verify-email-data-recovery.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var workflow struct {
		On          object `yaml:"on"`
		Concurrency object
		Jobs        map[string]struct {
			Environment string
			Permissions map[string]string
			Steps       []struct {
				Name, If, Run string
				Env           map[string]string
			}
		}
	}
	if err = yaml.Unmarshal(raw, &workflow); err != nil {
		t.Fatal(err)
	}
	job := workflow.Jobs["recovery"]
	if len(workflow.On) != 1 || workflow.On["workflow_dispatch"] == nil || workflow.Concurrency["group"] != "prod-deploy" || job.Environment != "prod" || !reflect.DeepEqual(job.Permissions, map[string]string{"contents": "read"}) {
		t.Fatal("the rehearsal can run outside the protected dispatch")
	}
	position, scripts := map[string]int{}, map[string]string{}
	for n, step := range job.Steps {
		position[step.Name], scripts[step.Name] = n, step.Run
		rehearsalOnly := step.If == "inputs.confirm == '"+rehearsalConfirm+"'"
		if signature := strings.Contains(step.Name, "signature"); signature != rehearsalOnly || !signature && step.If != "" {
			t.Fatalf("%s runs when %q", step.Name, step.If)
		}
		if strings.Contains(fmt.Sprint(step.Env), "secrets.") && n != len(job.Steps)-1 {
			t.Fatalf("%s has a secret", step.Name)
		}
	}
	last := job.Steps[len(job.Steps)-1]
	if last.Env["EMAIL_RECOVERY_APP_PASSWORD"] != mailboxRecoverySecretScope {
		t.Fatal("the app password is available outside the restore proof and its preflight")
	}
	run := func(script string, env map[string]string) (string, error) {
		command := exec.CommandContext(t.Context(), "bash", "-c", script) // #nosec G204 -- the workflow's own step.
		for key, value := range env {
			command.Env = append(command.Env, key+"="+value)
		}
		output, err := command.CombinedOutput()
		return string(output), err
	}
	guard := scripts["Require the confirmed first-attempt main dispatch"]
	for confirm, want := range map[string]bool{rehearsalConfirm: true, "verify-email-data-recovery": true, recoveryPreflightConfirm: true, mailboxBackupConfirm: true, nightlyCopyConfirm: true, rehearsalConfirm + "x": false, "": false} {
		env := confirmedInvocation()
		env["CONFIRM"], env["PATH"] = confirm, os.Getenv("PATH")
		if _, err := run(guard, env); (err == nil) != want {
			t.Errorf("the dispatch guard answered %t to %q", err == nil, confirm)
		}
		for key := range confirmedInvocation() {
			if want && strings.HasPrefix(key, "GITHUB_") && key != "GITHUB_SHA" && key != "GITHUB_RUN_ID" {
				other := confirmedInvocation()
				other["CONFIRM"], other["PATH"], other[key] = confirm, os.Getenv("PATH"), "other"
				if _, err := run(guard, other); err == nil {
					t.Errorf("the dispatch guard accepted another %s", key)
				}
			}
		}
	}
	const signature = "Verify the publisher's signature of the pinned candidate"
	if position[signature] > position[last.Name] || position["Install checksum-verified signature tools"] > position[signature] {
		t.Fatal("the candidate can start before its signature is verified")
	}
	for name, test := range map[string]struct {
		pin, cosign string
		want        bool
	}{
		"signed":   {fixtureV1Image, "exit 0", true},
		"unsigned": {fixtureV1Image, "exit 1", false},
		"unpinned": {"", "exit 0", false},
		"tag":      {recoveryV1Repository + ":latest", "exit 0", false},
		"other":    {fixtureImage, "exit 0", false},
	} {
		dir := t.TempDir()
		bin := filepath.Join(dir, "bin")
		pin := filepath.Join(dir, "scripts/verify-email-data-recovery/candidate-image.txt")
		err := errors.Join(os.MkdirAll(filepath.Dir(pin), 0o700), os.Mkdir(bin, 0o700), os.WriteFile(pin, []byte(test.pin+"\n"), 0o600),
			os.WriteFile(filepath.Join(bin, "cosign"), []byte("#!/bin/sh\necho private; printf '%s\\n' \"$@\" >'"+dir+"/args'\n"+test.cosign+"\n"), 0o700)) // #nosec G306 -- the stand-in must be executable.
		if err != nil {
			t.Fatal(err)
		}
		output, err := run("cd '"+dir+"'\n"+scripts[signature], map[string]string{"PATH": bin + ":/usr/bin:/bin"})
		if (err == nil) != test.want || strings.Contains(output, "private") {
			t.Errorf("%s: %v %q", name, err, output)
		}
		if test.want {
			args, _ := os.ReadFile(filepath.Join(dir, "args")) // #nosec G304 -- the stand-in's own file.
			if string(args) != "verify\n--certificate-identity\nhttps://github.com/devantler-tech/platform/.github/workflows/publish-private-mail-bootstrap.yaml@refs/heads/main\n--certificate-oidc-issuer\nhttps://token.actions.githubusercontent.com\n"+fixtureV1Image+"\n" {
				t.Errorf("another signature was verified: %s", args)
			}
		}
	}
	if committed := strings.TrimSpace(candidatePin); committed != "" && !candidateImage.MatchString(committed) {
		t.Error("the committed candidate is not the publisher's image by digest")
	}
}

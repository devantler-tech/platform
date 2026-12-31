package main

import (
	"context"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// The rehearsal of the 1.2.1 migration. It restores the newest backup that the normal
// schedule made, migrates that copy, and proves the result. It only reads the serving
// objects, and takes every fact that the setup needs from the restored copy.
const (
	rehearsalConfirm  = "rehearse-email-store-migration"
	rehearsalRuntime  = "1.2.1"
	rehearsalV1Server = "v" + rehearsalRuntime + "@sha256:ed3153af935f0125ed0424b2a6d7d5891915a9249189dda76860a27f906b64ea"
	migratedClaim     = "migrated"
	setupInputs       = "setup-inputs"
	// The size that the serving claim of 1.2.1 needs at least.
	migratedSize = "4Gi"
	// The rules of the candidate's pinned release (spam_rules.go).
	rehearsalSpamRules = 68
	rehearsalBackupAge = 36 * time.Hour
	// The messages whose bytes are read back.
	contentMessages = 50
)

// The image that migrates. It stays empty until a published digest is reviewed, and
// an empty pin refuses the rehearsal.
//
//go:embed candidate-image.txt
var candidatePin string

var (
	rehearsalPods  = []string{"migrate", "setup", "retire", "server"}
	candidateImage = regexp.MustCompile(`^` + regexp.QuoteMeta(recoveryV1Repository) + `@sha256:[0-9a-f]{64}$`)
	migrateMeasure = regexp.MustCompile(`(?m)^rehearsal seconds=([0-9]{1,5}) source_mib=([0-9]{1,6}) target_mib=([0-9]{1,6}) peak_mib=([0-9]{1,6}) tmp_mib=([0-9]{1,6}) memory_mib=([0-9]{1,6}) held_mib=([0-9]{1,6})$`)
	migrateRow     = regexp.MustCompile(`(?m)^Not accepted: ([0-9]{1,6}) ([A-Za-z0-9 ]{1,200})$`)
	migrateRefusal = regexp.MustCompile(`(?m)^Email store migration (refused|failed) at its ([a-z]+(?: [a-z]+)?)[.;]`)
	// The steps that private-mail-bootstrap migrate names. Nothing else is printed.
	migrateSteps = []string{"tool versions", "source volume", "target volume", "workspace", "preparation", "preview", "account census", "outbound queue", "claim", "copy", "verification", "report", "marker"}
)

func rehearsalPod(name string) bool { return slices.Contains(rehearsalPods, name) }

// rehearsalReport is everything the verdict line can carry.
type rehearsalReport struct {
	result   string
	measures []string
}

func (r *rehearsalReport) add(name string, value int) {
	r.measures = append(r.measures, name+"="+strconv.Itoa(value))
}

func (r *rehearsalReport) seconds(name string, since time.Time) {
	r.add(name+"_seconds", int(time.Since(since).Seconds()))
}

func (d *recoveryDriver) runRehearsal(ctx context.Context, output io.Writer, preflight func(context.Context) (string, error)) int {
	report := rehearsalReport{result: "UNVERIFIED"}
	name, steps := "EMAIL_STORE_REHEARSAL", d.rehearse
	if d.i.copyOnly {
		name, steps = "EMAIL_NIGHTLY_COPY", d.readNightlyCopy
	}
	runCtx, cancel := context.WithTimeout(ctx, recoveryRunLimit)
	defer cancel()
	err := steps(runCtx, &report, preflight)
	stage, cleanup := d.stage, "NOT_STARTED"
	if len(d.refs) != 0 || d.uncertain {
		cleanup = "RETAINED"
		// A refused or failed migration is an answer, so its copies are removed too. Cleanup
		// itself refuses before the transfer completed and its storage was proved.
		cleanupCtx, finish := context.WithTimeout(context.WithoutCancel(ctx), recoveryCleanupLimit)
		defer finish()
		if d.cleanupRestore(cleanupCtx) == nil {
			cleanup = "VERIFIED"
		}
	}
	rc := 2
	switch {
	case err == nil && cleanup == "VERIFIED":
		report.result, stage, rc = "PASS", "complete", 0
	case err == nil:
		report.result, stage = "UNVERIFIED", "cleanup"
	case report.result == "REFUSED" && cleanup == "VERIFIED":
		rc = 3
	}
	measures := ""
	if len(report.measures) != 0 {
		measures = " " + strings.Join(report.measures, " ")
	}
	if _, err = fmt.Fprintf(output, "%s=%s stage=%s%s cleanup=%s\n", name, report.result, stage, measures, cleanup); err != nil {
		return 2
	}
	return rc
}

func (d *recoveryDriver) rehearse(ctx context.Context, report *rehearsalReport, preflight func(context.Context) (string, error)) error {
	started := time.Now()
	if _, err := preflight(ctx); err != nil {
		return err
	}
	d.stage = "candidate-image"
	d.candidate = strings.TrimSuffix(candidatePin, "\n")
	if !candidateImage.MatchString(d.candidate) || storeV1(d.image) || publishedCandidate() != nil {
		return errors.New("candidate-image")
	}
	d.stage = "backup-selection"
	snapshot, age, err := d.newestBackup(ctx)
	if err != nil {
		return err
	}
	report.add("backup_age_minutes", int(age.Minutes()))
	reader, admin, err := d.restore(ctx, snapshot)
	if err != nil {
		return err
	}
	report.seconds("restore", started)
	report.result = "FAILED"
	copied, err := d.readCopy(ctx, reader, admin)
	if err != nil {
		return err
	}
	d.stage = "migration"
	if _, err = d.create(ctx, migratedStorage(d.i)); err != nil {
		return err
	}
	if err = d.migrate(ctx, report); err != nil {
		return err
	}
	d.stage = "setup"
	step := time.Now()
	if _, err = d.create(ctx, copied.inputs); err != nil {
		return err
	}
	if err = d.isolated(ctx); err != nil {
		return err
	}
	setup, err := d.runPod(ctx, rehearsalSetup(d.i, d.candidate), 6*time.Minute)
	if err != nil || setup.exit != 0 || !strings.Contains(setup.log, "Email configuration verified; recovery process stopped.") {
		return errors.New("setup")
	}
	report.seconds("setup", step)
	d.stage = "retire"
	if err = d.isolated(ctx); err != nil {
		return err
	}
	retired, err := d.runPod(ctx, rehearsalRetire(d.i, d.candidate), 4*time.Minute)
	if err != nil || retired.exit != 0 || !strings.Contains(retired.log, "The old Email store is retired; the migrated one may be served.") {
		return errors.New("retire")
	}
	step = time.Now()
	if err = d.proveMigrated(ctx, admin, copied, report, step); err != nil {
		return err
	}
	if err = d.isolated(ctx); err != nil {
		return err
	}
	report.seconds("total", started)
	return nil
}

// isolated requires that the policy still denies every connection, exactly as it was
// created. Nothing else keeps a server on the copy from sending.
func (d *recoveryDriver) isolated(ctx context.Context) error {
	stage := d.stage
	d.stage += "-isolation"
	policy, err := d.ref("CiliumNetworkPolicy", "isolation", d.i.namespace)
	if err != nil {
		return err
	}
	live, err := d.owned(ctx, policy)
	if err != nil || child(live, "metadata")["deletionTimestamp"] != nil || !admittedRecoveryObject(recoveryResources(d.i, "", "")[1], live) {
		return errors.New("isolation")
	}
	d.stage = stage
	return nil
}

// publishedCandidate requires that the publisher builds the candidate from the server
// whose store is proved here.
func publishedCandidate() error {
	publisher, err := os.Open(".github/workflows/publish-private-mail-bootstrap.yaml")
	if err != nil {
		return err
	}
	defer func() { _ = publisher.Close() }()
	return publishedV1Server(publisher, rehearsalV1Server)
}

// newestBackup selects the newest complete receipt of the serving claim. The backup's
// overall phase is no evidence for this volume; the receipt of its bytes is.
func (d *recoveryDriver) newestBackup(ctx context.Context) (string, time.Duration, error) {
	volumes, err := d.list(ctx, "PodVolumeBackup", "velero", "velero.io/pvc-uid="+d.source.claimUID)
	if err != nil {
		return "", 0, errors.New("backup-list")
	}
	scheduled := map[string]bool{}
	if d.i.copyOnly {
		if scheduled, err = d.scheduledBackups(ctx); err != nil {
			return "", 0, err
		}
	}
	var newest time.Time
	var selected object
	for _, volume := range volumes {
		completed, err := time.Parse(time.RFC3339, text(child(volume, "status"), "completionTimestamp"))
		if err == nil && sourceBackup(volume, d.source) && completed.After(newest) &&
			(!d.i.copyOnly || scheduled[text(items(child(volume, "metadata"), "ownerReferences")[0], "uid")]) {
			newest, selected = completed, volume
		}
	}
	age := time.Since(newest)
	if selected == nil || age < 0 || age > rehearsalBackupAge {
		return "", 0, errors.New("backup-age")
	}
	owner := items(child(selected, "metadata"), "ownerReferences")[0]
	backup, found, err := d.lookup(ctx, "Backup", text(owner, "name"), "velero")
	meta, status := child(backup, "metadata"), child(backup, "status")
	expires, expiry := time.Parse(time.RFC3339, text(status, "expiration"))
	if err != nil || !found || text(meta, "uid") != text(owner, "uid") || meta["deletionTimestamp"] != nil || expiry != nil ||
		!expires.After(time.Now().Add(time.Hour)) || (text(status, "phase") != "Completed" && text(status, "phase") != "PartiallyFailed") {
		return "", 0, errors.New("backup-owner")
	}
	return text(child(selected, "status"), "snapshotID"), age, nil
}

var backupSnapshot = regexp.MustCompile(`^[0-9a-f]{32,64}$`)

func sourceBackup(volume object, source sourceIdentity) bool {
	meta, spec, status := child(volume, "metadata"), child(volume, "spec"), child(volume, "status")
	pod, progress, owners := child(spec, "pod"), child(status, "progress"), items(meta, "ownerReferences")
	total, counted := progress["totalBytes"].(float64)
	return source.claimUID != "" && text(meta, "namespace") == "velero" && meta["deletionTimestamp"] == nil &&
		text(child(meta, "labels"), "velero.io/pvc-uid") == source.claimUID &&
		len(owners) == 1 && text(owners[0], "apiVersion") == "velero.io/v1" && text(owners[0], "kind") == "Backup" && owners[0]["controller"] == true &&
		text(pod, "name") == "private-mail-0" && text(pod, "namespace") == "private-mail" && text(spec, "volume") == source.volume &&
		text(spec, "backupStorageLocation") == "default" && text(spec, "uploaderType") == "kopia" && text(status, "phase") == "Completed" &&
		backupSnapshot.MatchString(text(status, "snapshotID")) && counted && total > 0 && progress["bytesDone"] == total
}

// copiedStore is what the restored copy held before the migration.
type copiedStore struct {
	account  string
	marker   object
	census   storeCensus
	contents storeContents
	inputs   object
}

// readCopy reads the restored 0.16 copy and puts a diagnostic folder on it. It adds no
// message: the task that a new message makes stays pending in the recovery mode, and the
// migration refuses a store that has one. The reader ends before the migration, which
// also refuses a store that a server has open.
func (d *recoveryDriver) readCopy(ctx context.Context, reader ownedReference, admin string) (copiedStore, error) {
	var copied copiedStore
	endpoint, stop, err := d.openReader(ctx, "reader", reader.uid)
	if err != nil {
		return copied, err
	}
	defer stop()
	person, manager, err := copyClients(endpoint, admin)
	if err != nil {
		return copied, err
	}
	d.stage = "reader-session"
	if err = person.session(ctx); err != nil {
		return copied, err
	}
	copied.account = person.account
	d.stage = "reader-marker"
	nonce, err := randomRecoveryValue()
	if err != nil {
		return copied, err
	}
	made, err := person.call(ctx, "Mailbox/set", object{"create": object{"proof": object{"name": "Email store rehearsal " + nonce, "isSubscribed": false}}})
	if err != nil {
		return copied, err
	}
	copied.marker = object{"id": text(child(child(made, "created"), "proof"), "id"), "name": "Email store rehearsal " + nonce}
	if err = person.verifyFolder(ctx, copied.marker); err != nil {
		return copied, err
	}
	if copied.contents, err = d.takeContents(ctx, "reader", person); err != nil {
		return copied, err
	}
	if copied.census, err = d.takeCensus(ctx, "reader", person); err != nil {
		return copied, err
	}
	d.stage = "reader-accounts"
	accounts, err := manager.copiedAccounts(ctx)
	if err != nil {
		return copied, err
	}
	if copied.inputs, err = setupSecret(d.i, accounts); err != nil {
		return copied, err
	}
	stop()
	d.stage = "reader-stop"
	return copied, d.remove(ctx, reader)
}

// copyClients sign in to a restored copy with its own recovery administrator, also as
// the mailbox. No credential of the serving account is needed or read.
func copyClients(endpoint, admin string) (person, manager *mailboxClient, err error) {
	if person, err = newMailboxClient(endpoint, admin); err != nil {
		return nil, nil, err
	}
	if manager, err = newMailboxClient(endpoint, admin); err != nil {
		return nil, nil, err
	}
	person.user, person.disposable, manager.user = companyMailbox+"%restore", true, "restore"
	return person, manager, nil
}

// verifyFolder binds a store to this rehearsal.
func (c *mailboxClient) verifyFolder(ctx context.Context, marker object) error {
	if !mailboxIDPattern.MatchString(text(marker, "id")) {
		return errors.New("marker-folder")
	}
	result, err := c.call(ctx, "Mailbox/get", object{"ids": []any{marker["id"]}, "properties": []any{"id", "name"}})
	if err != nil {
		return err
	}
	if list := items(result, "list"); len(list) != 1 || list[0]["id"] != marker["id"] || list[0]["name"] != marker["name"] {
		return errors.New("marker-folder")
	}
	return nil
}

// manage calls the server's own API as the copy's recovery administrator.
func (c *mailboxClient) manage(ctx context.Context, calls ...[]any) ([]object, error) {
	body, err := json.Marshal(object{"using": []any{"urn:ietf:params:jmap:core", "urn:stalwart:jmap"}, "methodCalls": calls})
	if err != nil {
		return nil, errors.New("manage-input")
	}
	data, err := c.request(ctx, "POST", "/jmap", "application/json", body)
	if err != nil {
		return nil, err
	}
	var envelope struct{ MethodResponses [][]any }
	if json.Unmarshal(data, &envelope) != nil || len(envelope.MethodResponses) != len(calls) {
		return nil, errors.New("manage-receipt")
	}
	var results []object
	for n, response := range envelope.MethodResponses {
		if len(response) != 3 || response[0] != calls[n][0] || response[2] != calls[n][2] {
			return nil, errors.New("manage-receipt")
		}
		result, ok := response[1].(map[string]any)
		if !ok {
			return nil, errors.New("manage-receipt")
		}
		results = append(results, result)
	}
	return results, nil
}

// mailAccounts are the names that the setup declares.
type mailAccounts struct {
	domain, maintainer, agent, administrator string
	aliases                                  []string
	agentAliases                             []string
}

// copiedAccounts reads the three mailbox roles and recognizes the optional, separately
// managed booking account. The rehearsal needs no private input of the serving deployment.
func (c *mailboxClient) copiedAccounts(ctx context.Context) (mailAccounts, error) {
	everything := func(kind string) object {
		return object{"#ids": object{"resultOf": "query", "name": "x:" + kind + "/query", "path": "/ids"}}
	}
	fields := everything("Account")
	fields["properties"] = []any{"id", "name", "@type", "domainId", "roles", "aliases", "description"}
	results, err := c.manage(ctx, []any{"x:Account/query", object{"calculateTotal": true}, "query"}, []any{"x:Account/get", fields, "accounts"})
	if err != nil {
		return mailAccounts{}, err
	}
	names := everything("Domain")
	names["properties"] = []any{"id", "name"}
	domains, err := c.manage(ctx, []any{"x:Domain/query", object{}, "query"}, []any{"x:Domain/get", names, "domains"})
	if err != nil {
		return mailAccounts{}, err
	}
	return declaredAccounts(items(results[1], "list"), items(domains[1], "list"))
}

func declaredAccounts(accounts, domains []object) (mailAccounts, error) {
	refused := errors.New("copied-accounts")
	local, domain, _ := strings.Cut(companyMailbox, "@")
	found, id := mailAccounts{domain: domain, aliases: []string{}}, ""
	for _, entry := range domains {
		if text(entry, "name") == domain {
			id = text(entry, "id")
		}
	}
	if id == "" || len(accounts) < 3 || len(accounts) > 4 {
		return mailAccounts{}, refused
	}
	seenBooking := false
	for _, account := range accounts {
		name, role, aliases := text(account, "name"), text(child(account, "roles"), "@type"), child(account, "aliases")
		if strings.EqualFold(name, "portal-booking") {
			if seenBooking || name != "portal-booking" || role != "User" || text(account, "@type") != "User" ||
				text(account, "domainId") != id || len(aliases) != 0 || text(account, "description") != "Managed portal appointment calendar service" {
				return mailAccounts{}, refused
			}
			seenBooking = true
			continue
		}
		target := &found.agent
		switch {
		case name == local:
			target = &found.maintainer
		case role == "Admin":
			target = &found.administrator
		}
		if name == "" || *target != "" || text(account, "@type") != "User" || text(account, "domainId") != id ||
			(target != &found.administrator && role != "User") || (target == &found.administrator && len(aliases) != 0) {
			return mailAccounts{}, refused
		}
		*target = name
		for n := range len(aliases) {
			alias := child(aliases, strconv.Itoa(n))
			localName := text(alias, "name")
			if localName == "" || text(alias, "domainId") != id {
				return mailAccounts{}, refused
			}
			if target == &found.agent {
				// Setup declares enabled aliases without descriptions. The two
				// supported server versions use different names for this flag.
				enabled, legacy := alias["enabled"]
				enable, current := alias["enable"]
				if legacy == current || (enabled != true && enable != true) || alias["description"] != nil {
					return mailAccounts{}, refused
				}
				found.agentAliases = append(found.agentAliases, localName)
			} else {
				found.aliases = append(found.aliases, localName+"@"+domain)
			}
		}
	}
	if found.maintainer == "" || found.agent == "" || found.administrator == "" {
		return mailAccounts{}, refused
	}
	return found, nil
}

// setupSecret holds the setup's inputs: the copy's names, and generated credentials in
// the accepted form that open nothing outside the copy.
func setupSecret(i invocation, accounts mailAccounts) (object, error) {
	data := object{}
	settingsInput := object{"domain": accounts.domain, "hostname": "mail." + accounts.domain,
		"maintainer": accounts.maintainer, "agent": accounts.agent, "administrator": accounts.administrator}
	if len(accounts.agentAliases) != 0 {
		settingsInput["agentAliases"] = accounts.agentAliases
	}
	settings, err := json.Marshal(settingsInput)
	if err != nil {
		return nil, errors.New("setup-inputs")
	}
	aliases, err := json.Marshal(accounts.aliases)
	if err != nil {
		return nil, errors.New("setup-inputs")
	}
	data["settings.json"], data["maintainer-aliases"] = string(settings), string(aliases)
	for _, name := range []string{"administrator-password", "maintainer-password", "agent-password", "relay-username", "relay-password"} {
		value, err := randomRecoveryValue()
		if err != nil {
			return nil, err
		}
		switch name {
		case "relay-username":
			value = "AKIA" + strings.ToUpper(value[:16])
		case "relay-password":
			value = base64.StdEncoding.EncodeToString(append([]byte{4}, value[:32]...))
		}
		data[name] = value
	}
	secret := recoveryManifest(i, "Secret", setupInputs, i.namespace, "v1")
	secret["type"], secret["stringData"] = "Opaque", data
	return secret, nil
}

func migratedStorage(i invocation) object {
	claim := recoveryManifest(i, "PersistentVolumeClaim", migratedClaim, i.namespace, "v1")
	claim["spec"] = object{"storageClassName": i.namespace, "accessModes": []any{"ReadWriteOnce"}, "resources": object{"requests": object{"storage": migratedSize}}}
	return claim
}

func (d *recoveryDriver) observeMigratedStorage(ctx context.Context) error {
	return d.observeStorage(ctx, migratedClaim, &d.migratedVolume, &d.migratedVolumeUID, &d.migratedPVUID)
}

// migrateScript measures the volumes as the file system counts them, because that is
// what a claim's size bounds. A sample a second can miss a shorter peak. No part of
// measuring can end the script or change the migration's exit. memory_mib counts the
// page cache, which the kernel takes back; held_mib is the part that it cannot.
const migrateScript = `used() { set -- $(df -Pm "$1" 2>/dev/null | tail -n 1); case "${3:-}" in '' | *[!0-9]*) echo 0 ;; *) echo "$3" ;; esac; }
started=$(date +%s)
(
  set +e
  peak=0
  scratch=0
  held=0
  while :; do
    now=$(used /var/lib/stalwart)
    [ "$now" -le "$peak" ] || peak=$now
    now=$(used /tmp)
    [ "$now" -le "$scratch" ] || scratch=$now
    now=0
    while read -r kind bytes; do case $kind in anon | shmem | slab_unreclaimable) now=$((now + bytes)) ;; esac; done </sys/fs/cgroup/memory.stat
    [ "$now" -le "$held" ] || held=$now
    echo "$peak $scratch $((held / 1048576))" >/tmp/peak.new && mv /tmp/peak.new /tmp/peak
    sleep 1
  done
) 2>/dev/null &
sampler=$!
status=0
/usr/local/bin/private-mail-bootstrap migrate --source=/var/lib/stalwart-v2 --target=/var/lib/stalwart --rerun --attempt=email-data-encrypted-1x || status=$?
kill "$sampler" 2>/dev/null || :
peaks=$(cat /tmp/peak 2>/dev/null) || :
peaks=${peaks:-0 0 0}
set -- $peaks
memory=$(cat /sys/fs/cgroup/memory.peak 2>/dev/null) || memory=0
echo "rehearsal seconds=$(($(date +%s) - started)) source_mib=$(used /var/lib/stalwart-v2) target_mib=$(used /var/lib/stalwart) peak_mib=$1 tmp_mib=$2 memory_mib=$((memory / 1048576)) held_mib=$3"
exit "$status"
`

// What production's containers may use. A test compares it with the overlay.
var rehearsalResources = map[string]object{
	"migrate": {"requests": object{"cpu": "50m", "memory": "256Mi"}, "limits": object{"cpu": "1", "memory": "2Gi"}},
	"setup":   {"requests": object{"cpu": "50m", "memory": "128Mi"}, "limits": object{"cpu": "1", "memory": "512Mi"}},
	"retire":  {"requests": object{"cpu": "10m", "memory": "32Mi"}, "limits": object{"cpu": "100m", "memory": "64Mi"}},
	"server":  {"requests": object{"cpu": "50m", "memory": "128Mi"}, "limits": object{"cpu": "1", "memory": "512Mi"}},
}

// rehearsalPodManifest is the reader's Pod with another step of the candidate image.
func rehearsalPodManifest(i invocation, image, name string, command, env, mounts []any, volumes ...any) object {
	pod := recoveryReader(i, image)
	child(pod, "metadata")["name"] = name
	container := items(child(pod, "spec"), "containers")[0]
	container["name"], container["command"], container["volumeMounts"] = name, command, mounts
	delete(container, "env")
	if env != nil {
		container["env"] = env
	}
	container["resources"] = rehearsalResources[name]
	spec := child(pod, "spec")
	declared, _ := spec["volumes"].([]any)
	spec["volumes"] = append(volumes, declared[len(declared)-1])
	return excludePodVolumes(pod)
}

var (
	migratedVolume = object{"name": migratedClaim, "persistentVolumeClaim": object{"claimName": migratedClaim}}
	configVolume   = object{"name": "config", "configMap": object{"name": "datastore", "defaultMode": float64(292)}}
	migratedMounts = []any{object{"name": migratedClaim, "mountPath": "/var/lib/stalwart"}, object{"name": "config", "mountPath": "/etc/stalwart", "readOnly": true}, object{"name": "tmp", "mountPath": "/tmp"}}
)

func rehearsalMigrate(i invocation, image string) object {
	pod := rehearsalPodManifest(i, image, "migrate", []any{"/bin/sh", "-euc", migrateScript}, nil,
		[]any{object{"name": "data", "mountPath": "/var/lib/stalwart-v2", "readOnly": true}, object{"name": migratedClaim, "mountPath": "/var/lib/stalwart"}, object{"name": "tmp", "mountPath": "/tmp"}},
		object{"name": "data", "persistentVolumeClaim": object{"claimName": "data"}}, migratedVolume)
	// The scratch copy of the settings, accounts and queue is in this memory, which counts
	// towards the limit and ends with the Pod.
	volumes, _ := child(pod, "spec")["volumes"].([]any)
	volumes[len(volumes)-1] = object{"name": "tmp", "emptyDir": object{"medium": "Memory", "sizeLimit": "256Mi"}}
	return pod
}

// The arguments of production's activation. A test compares them with the overlay, so
// that what the rehearsal ran is what takes over. The setup refuses a volume that the
// migration did not finish.
var (
	migrateArguments = []any{"--source=/var/lib/stalwart-v2", "--target=/var/lib/stalwart", "--rerun", "--attempt=email-data-encrypted-1x"}
	setupArguments   = []any{"--proxy-client-ip=true", "--mail-proxy-source=10.0.1.250", "--hostname=mail.devantler.tech", "--web-hostname=stalwart.platform.devantler.tech",
		"--mta-sts-enforce", "--runtime-version=" + rehearsalRuntime, "--migrated-store", "--webmail-hostname=mail.platform.devantler.tech",
		"--portal-booking-account", "--bookkeeper-sandbox-mailbox"}
	retireArguments = []any{"--source=/var/lib/stalwart-v2", "--target=/var/lib/stalwart", "--attempt=email-data-encrypted-1x"}
)

func rehearsalSetup(i invocation, image string) object {
	return rehearsalPodManifest(i, image, "setup", append([]any{"/usr/local/bin/private-mail-bootstrap", "bootstrap"}, setupArguments...), nil,
		append(slices.Clone(migratedMounts), object{"name": "inputs", "mountPath": "/etc/private-mail", "readOnly": true}),
		migratedVolume, configVolume, object{"name": "inputs", "secret": object{"secretName": setupInputs, "defaultMode": float64(288)}})
}

// rehearsalRetire marks both copies, as the last step before production's server.
func rehearsalRetire(i invocation, image string) object {
	return rehearsalPodManifest(i, image, "retire", append([]any{"/usr/local/bin/private-mail-bootstrap", "retire"}, retireArguments...), nil,
		[]any{object{"name": "data", "mountPath": "/var/lib/stalwart-v2"}, object{"name": migratedClaim, "mountPath": "/var/lib/stalwart"}},
		object{"name": "data", "persistentVolumeClaim": object{"claimName": "data"}}, migratedVolume)
}

// rehearsalServer starts the migrated store as it would serve, because only a normal
// start runs the rules task. The queue is empty and every connection is denied.
func rehearsalServer(i invocation, image string) object {
	reader := items(child(recoveryReader(i, image), "spec"), "containers")[0]
	env, _ := reader["env"].([]any)
	return rehearsalPodManifest(i, image, "server", readerCommand(image), env[len(env)-1:], migratedMounts, migratedVolume, configVolume)
}

type podResult struct {
	exit int
	log  string
}

// runPod runs one step to its end and reads its own short output. A Pod that does not
// end in time is an answer too: the caller fails, and cleanup removes it.
func (d *recoveryDriver) runPod(ctx context.Context, manifest object, limit time.Duration) (podResult, error) {
	pod, err := d.create(ctx, manifest)
	if err != nil {
		return podResult{}, err
	}
	result := podResult{exit: -1}
	err = waitRecovery(ctx, limit, func() (bool, error) {
		live, err := d.owned(ctx, pod)
		if err != nil {
			return false, err
		}
		phase := text(child(live, "status"), "phase")
		if phase != "Succeeded" && phase != "Failed" {
			return false, nil
		}
		if statuses := items(child(live, "status"), "containerStatuses"); len(statuses) == 1 {
			if exit, stated := child(child(statuses[0], "state"), "terminated")["exitCode"].(float64); stated {
				result.exit = int(exit)
			}
		}
		return true, nil
	})
	if pod.name == "migrate" {
		// Cleanup removes only storage that it knows, also after a step that hangs.
		if observed := d.observeMigratedStorage(ctx); err == nil {
			err = observed
		}
	}
	if err != nil {
		return result, err
	}
	if data, err := d.k.call(ctx, nil, "logs", pod.name, "--namespace="+d.i.namespace, "--tail=100"); err == nil {
		result.log = string(data)
	}
	return result, d.remove(ctx, pod)
}

func (d *recoveryDriver) migrate(ctx context.Context, report *rehearsalReport) error {
	result, err := d.runPod(ctx, rehearsalMigrate(d.i, d.candidate), 12*time.Minute)
	if err != nil {
		return err
	}
	measured := migrateMeasure.FindStringSubmatch(result.log)
	if measured != nil {
		for n, name := range []string{"copy_seconds", "source_mib", "target_mib", "target_peak_mib", "copy_tmp_mib", "copy_memory_mib", "copy_held_mib"} {
			value, _ := strconv.Atoi(measured[n+1])
			report.add(name, value)
		}
	}
	// A size of 0 was not read. A peak of 0 only says that the sampler ended early.
	if (result.exit == 0 || result.exit == 4) && (measured == nil || slices.Contains(measured[2:4], "0")) {
		return errors.New("migration-measure")
	}
	refused := false
	if step := migrateRefusal.FindStringSubmatch(result.log); step != nil && slices.Contains(migrateSteps, step[2]) {
		d.stage = "migration-" + strings.ReplaceAll(step[2], " ", "-")
		refused = step[1] == "refused"
	}
	if rows := refusedRows(result.log); rows != "" {
		report.measures = append(report.measures, "refused_rows="+rows)
	}
	switch result.exit {
	case 0:
		return nil
	case 4:
		// Migrated and verified, but its marker may not be on the disk. The setup mounts
		// the volume anew and decides.
		report.add("marker_unsynced", 1)
		return nil
	case 2:
		// A shell also ends with 2 when the migration never ran.
		if refused {
			report.result = "REFUSED"
		}
	}
	return errors.New("migration-failed")
}

// refusedRows repeats the rows that the migration did not accept, and only in the words
// of its reviewed list.
func refusedRows(log string) string {
	known, err := os.ReadFile("scripts/private-mail-config/migration-words.txt")
	if err != nil {
		return ""
	}
	var rows []string
	for _, row := range migrateRow.FindAllStringSubmatch(log, -1) {
		words := strings.Fields(row[2])
		if len(words) == 5 && !slices.ContainsFunc(words, func(word string) bool { return !slices.Contains(strings.Fields(string(known)), word) }) {
			rows = append(rows, strings.Join(words, ".")+":"+row[1])
		}
	}
	return strings.Join(rows, ",")
}

// proveMigrated reads the migrated store back: the same account, this rehearsal's
// folder, every message, every count, and the rules task.
func (d *recoveryDriver) proveMigrated(ctx context.Context, admin string, copied copiedStore, report *rehearsalReport, started time.Time) error {
	d.stage = "server"
	if err := d.isolated(ctx); err != nil {
		return err
	}
	server, err := d.create(ctx, rehearsalServer(d.i, d.candidate))
	if err != nil {
		return err
	}
	if err = d.waitRunning(ctx, server, 4*time.Minute); err != nil {
		return err
	}
	endpoint, stop, err := d.openReader(ctx, "server", server.uid)
	if err != nil {
		return err
	}
	defer stop()
	report.seconds("ready", started)
	person, manager, err := copyClients(endpoint, admin)
	if err != nil {
		return err
	}
	person.account = copied.account
	d.stage = "server-session"
	if err = person.session(ctx); err != nil {
		return err
	}
	d.stage = "server-marker"
	if err = person.verifyFolder(ctx, copied.marker); err != nil {
		return err
	}
	contents, err := d.takeContents(ctx, "server", person)
	if err != nil {
		return err
	}
	if counts, equal := copied.contents.compare(contents); !equal {
		d.stage = "server-contents-differ"
		report.reportDifferences(counts)
		return errors.New("server-contents")
	}
	census, err := d.takeCensus(ctx, "server", person)
	if err != nil {
		return err
	}
	d.stage = "server-census-comparison"
	if census != copied.census {
		return errors.New("server-census")
	}
	if err = d.proveQueue(ctx, manager, server, report); err != nil {
		return err
	}
	d.stage = "server-spam-rules"
	if err = d.updateRules(ctx, manager, report); err != nil {
		return err
	}
	d.stage = "server-storage"
	return d.observeMigratedStorage(ctx)
}

func (c *mailboxClient) total(ctx context.Context, kind string) (int, error) {
	results, err := c.manage(ctx, []any{"x:" + kind + "/query", object{"limit": 1, "calculateTotal": true}, "total"})
	if err != nil {
		return 0, err
	}
	return queryTotal(results[0])
}

func (d *recoveryDriver) updateRules(ctx context.Context, manager *mailboxClient, report *rehearsalReport) error {
	rules, err := manager.total(ctx, "SpamRule")
	if err != nil {
		return err
	}
	report.add("spam_rules_before", rules)
	// Rules that are already the release's would prove nothing about the task.
	if rules == rehearsalSpamRules {
		return errors.New("rules-before")
	}
	task, err := manager.manage(ctx, []any{"x:Task/set", object{"create": object{"rules": object{"@type": "SpamFilterMaintenance", "maintenanceType": "updateRules"}}}, "task"})
	if err != nil || text(child(child(task[0], "created"), "rules"), "id") == "" {
		return errors.New("rules-task")
	}
	err = waitRecovery(ctx, time.Minute, func() (bool, error) {
		rules, err = manager.total(ctx, "SpamRule")
		return rules == rehearsalSpamRules, err
	})
	report.add("spam_rules_after", rules)
	return err
}

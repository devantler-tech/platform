// Command verify-portal-db-restore proves that a fresh online backup of the
// business-site portal database restores through its Barman Cloud plugin
// ObjectStore into a separate namespace that cannot reach production. The live
// database keeps serving throughout and is never restored over.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/devantler-tech/platform/internal/restoreproof"
)

type object = map[string]any

// source is what the restore plan copies from the live database. Any change to
// it while the proof runs refuses the proof.
type source struct {
	UID, StoreUID, Image, Size, Host string
	Generation, StoreGeneration      int
}

// receipt is the completed fresh backup the restore must recover.
type receipt struct {
	Name, BackupID, EndWAL string
}

// inventory holds aggregates only: the database owner, the migration ledger's
// size and highest version, and each table's row count. No row content leaves
// the database.
type inventory struct {
	Owner   string           `json:"databaseOwner"`
	Ledger  bool             `json:"ledgerPresent"`
	Applied int64            `json:"appliedMigrations"`
	Highest int64            `json:"highestVersion"`
	Tables  map[string]int64 `json:"tables"`
}

var errRefused = errors.New("safety check failed")
var digits = regexp.MustCompile(`^[1-9][0-9]{0,19}$`)
var commit = regexp.MustCompile(`^[0-9a-f]{40}$`)
var uuid = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)
var endpoint = regexp.MustCompile(`^https://([0-9a-f]{32}\.r2\.cloudflarestorage\.com)$`)
var backupIDPattern = regexp.MustCompile(`^[0-9]{8}T[0-9]{6}$`)
var walPattern = regexp.MustCompile(`^[0-9A-F]{24}$`)
var imagePattern = regexp.MustCompile(`^ghcr\.io/cloudnative-pg/postgresql:18\.[0-9]+-[a-z0-9-]+$`)
var sizePattern = regexp.MustCompile(`^[1-9][0-9]*(Mi|Gi)$`)

const (
	sourceNamespace = "business-site"
	clusterName     = "business-site-portal-db"
	storeName       = "business-site-portal-db"
	credential      = "business-site-portal-db-backup-r2"
	destination     = "s3://platform-backups/cnpg/business-site-portal-db"
	plugin          = "barman-cloud.cloudnative-pg.io"
	databaseName    = "portal"
	databaseOwner   = "portal_migrator"
	ledgerTable     = "portal_schema_version"
	// The live claims are on Longhorn V2, whose volumes outlive their claim. The
	// restore must leave nothing behind, so it uses an hcloud volume, which an
	// admission policy refuses on any Pod not pinned to the baseline workers.
	liveStorageClass = "longhorn-v2"
	storageClass     = "hcloud"
	baselineLabel    = "platform.devantler.tech/baseline-worker"
	priorityClass    = "hcloud-volume-workload"
	ownerKey         = "platform.devantler.tech/restore-proof-run"
	backupPrefix     = "business-site-portal-db-restore-proof-"
	restorePrefix    = "portal-db-restore-"
	isolationPolicy  = "restore-isolation"
	liveService      = "business-site-portal-db-rw.business-site.svc.cluster.local"
)

func value(o object, path ...string) any  { return restoreproof.Value(o, path...) }
func str(o object, path ...string) string { return restoreproof.String(o, path...) }
func number(o object, path ...string) int { return restoreproof.Number(o, path...) }
func ready(o object, kind string) bool    { return restoreproof.Ready(o, kind) }
func credentialRefs(name string) object {
	refs := object{}
	for field, key := range map[string]string{"accessKeyId": "ACCESS_KEY_ID", "secretAccessKey": "SECRET_ACCESS_KEY", "region": "REGION"} {
		refs[field] = object{"name": name, "key": key}
	}
	return refs
}

// validateSource accepts only the healthy, archiving portal database and the
// one ObjectStore it archives to, and returns what the restore plan copies.
func validateSource(c, s object) (source, error) {
	uid := str(c, "metadata", "uid")
	instances := number(c, "spec", "instances")
	if str(c, "metadata", "name") != clusterName || str(c, "metadata", "namespace") != sourceNamespace || !uuid.MatchString(uid) || value(c, "metadata", "deletionTimestamp") != nil || number(c, "metadata", "generation") < 1 || instances < 1 || number(c, "status", "readyInstances") != instances || !ready(c, "Ready") || !ready(c, "ContinuousArchiving") {
		return source{}, errRefused
	}
	if str(c, "spec", "bootstrap", "initdb", "database") != databaseName || str(c, "spec", "bootstrap", "initdb", "owner") != databaseOwner {
		return source{}, errRefused
	}
	p, _ := value(c, "spec", "plugins").([]any)
	if len(p) != 1 {
		return source{}, errRefused
	}
	// The archive's server name is the cluster name, written out or left to the
	// plugin's default. The plan below reads that archive and no other.
	entry, _ := p[0].(map[string]any)
	parameters := entry["parameters"]
	if entry["name"] != plugin || entry["enabled"] != true || entry["isWALArchiver"] != true ||
		(!reflect.DeepEqual(parameters, object{"barmanObjectName": storeName}) &&
			!reflect.DeepEqual(parameters, object{"barmanObjectName": storeName, "serverName": clusterName})) {
		return source{}, errRefused
	}
	if str(s, "metadata", "name") != storeName || str(s, "metadata", "namespace") != sourceNamespace || !uuid.MatchString(str(s, "metadata", "uid")) || number(s, "metadata", "generation") < 1 || value(s, "metadata", "deletionTimestamp") != nil || str(s, "spec", "configuration", "destinationPath") != destination {
		return source{}, errRefused
	}
	host := endpoint.FindStringSubmatch(str(s, "spec", "configuration", "endpointURL"))
	if len(host) != 2 || !reflect.DeepEqual(value(s, "spec", "configuration", "s3Credentials"), credentialRefs(credential)) {
		return source{}, errRefused
	}
	image, size := str(c, "spec", "imageName"), str(c, "spec", "storage", "size")
	if !imagePattern.MatchString(image) || !sizePattern.MatchString(size) || str(c, "spec", "storage", "storageClass") != liveStorageClass || str(c, "spec", "affinity", "nodeSelector", baselineLabel) != "true" {
		return source{}, errRefused
	}
	return source{uid, str(s, "metadata", "uid"), image, size, host[1], number(c, "metadata", "generation"), number(s, "metadata", "generation")}, nil
}

func backupRequest(run string) object {
	return object{"apiVersion": "postgresql.cnpg.io/v1", "kind": "Backup", "metadata": metadata(backupPrefix+run, sourceNamespace, run), "spec": backupSpec()}
}
func backupSpec() object {
	return object{"cluster": object{"name": clusterName}, "method": "plugin", "pluginConfiguration": object{"name": plugin}, "target": "primary"}
}

// validateBackup accepts only this run's own completed plugin backup of the
// live cluster, taken after the request was created.
func validateBackup(b object, run, uid, clusterUID string) (receipt, error) {
	if str(b, "metadata", "name") != backupPrefix+run || str(b, "metadata", "namespace") != sourceNamespace || str(b, "metadata", "uid") != uid || str(b, "metadata", "labels", ownerKey) != run || value(b, "metadata", "deletionTimestamp") != nil || !reflect.DeepEqual(value(b, "spec"), backupSpec()) {
		return receipt{}, errRefused
	}
	if str(b, "status", "phase") != "completed" || str(b, "status", "method") != "plugin" || str(b, "status", "pluginMetadata", "clusterUID") != clusterUID || str(b, "status", "pluginMetadata", "name") != plugin || !backupIDPattern.MatchString(str(b, "status", "backupId")) || !walPattern.MatchString(str(b, "status", "endWal")) {
		return receipt{}, errRefused
	}
	created, ec := time.Parse(time.RFC3339, str(b, "metadata", "creationTimestamp"))
	started, es := time.Parse(time.RFC3339, str(b, "status", "startedAt"))
	stopped, ep := time.Parse(time.RFC3339, str(b, "status", "stoppedAt"))
	if ec != nil || es != nil || ep != nil || started.Before(created) || stopped.Before(started) {
		return receipt{}, errRefused
	}
	return receipt{backupPrefix + run, str(b, "status", "backupId"), str(b, "status", "endWal")}, nil
}

func metadata(name, namespace, run string) object {
	return object{"name": name, "namespace": namespace, "labels": object{ownerKey: run, "app.kubernetes.io/managed-by": "github-actions"}}
}
func resources(run string, s source, backupID string) []object {
	ns := restorePrefix + run
	meta := metadata(ns, "", run)
	delete(meta, "namespace")
	meta["labels"].(map[string]any)["pod-security.kubernetes.io/enforce"] = "restricted"
	spec := restoreClusterSpec(s.Image, s.Size)
	spec["bootstrap"] = object{"recovery": object{"source": "portal", "recoveryTarget": object{"backupID": backupID}}}
	spec["externalClusters"] = []any{object{"name": "portal", "plugin": object{"name": plugin, "parameters": object{"barmanObjectName": "portal-db-restore", "serverName": clusterName}}}}
	return []object{
		{"apiVersion": "v1", "kind": "Namespace", "metadata": meta},
		{"apiVersion": "cilium.io/v2", "kind": "CiliumNetworkPolicy", "metadata": metadata(isolationPolicy, ns, run), "spec": object{
			"endpointSelector": object{}, "ingress": []any{},
			// A later allow policy must not expose a restored workload to the gateway.
			"ingressDeny": []any{object{"fromEntities": []any{"ingress", "world"}}},
			"egressDeny":  []any{object{"toEndpoints": []any{object{"matchLabels": object{"k8s:io.kubernetes.pod.namespace": sourceNamespace}}}}},
			"egress": []any{
				object{"toEntities": []any{"kube-apiserver"}},
				// Intercept DNS on cold nodes so Cilium can learn the R2 IPs.
				object{"toEndpoints": []any{object{"matchLabels": object{"k8s:io.kubernetes.pod.namespace": "kube-system", "k8s-app": "kube-dns"}}}, "toPorts": []any{object{"ports": []any{object{"port": "53", "protocol": "UDP"}, object{"port": "53", "protocol": "TCP"}}, "rules": object{"dns": []any{object{"matchPattern": "*"}}}}}},
				object{"toFQDNs": []any{object{"matchName": s.Host}}, "toPorts": []any{object{"ports": []any{object{"port": "443", "protocol": "TCP"}}}}},
			},
		}},
		// Read-only use of the live archive: no retention policy, and the
		// restored Cluster names no WAL archiver, so nothing writes to it.
		{"apiVersion": "barmancloud.cnpg.io/v1", "kind": "ObjectStore", "metadata": metadata("portal-db-restore", ns, run), "spec": object{"configuration": object{"destinationPath": destination, "endpointURL": "https://" + s.Host, "s3Credentials": credentialRefs(credential), "wal": object{"compression": "gzip"}, "data": object{"compression": "gzip"}}}},
		{"apiVersion": "postgresql.cnpg.io/v1", "kind": "Cluster", "metadata": metadata("restore", ns, run), "spec": spec},
	}
}

func restoreClusterSpec(image, size string) object {
	return object{
		"instances": 1, "imageName": image, "enableSuperuserAccess": false, "enablePDB": false,
		"priorityClassName": priorityClass,
		"affinity":          object{"nodeSelector": object{baselineLabel: "true"}},
		"storage":           object{"size": size, "storageClass": storageClass},
		"resources":         object{"requests": object{"cpu": "50m", "memory": "256Mi"}, "limits": object{"cpu": "1", "memory": "1Gi"}},
	}
}

// checkInventory refuses a snapshot that is not the portal database or whose
// ledger is not the contiguous run of versions the migrations record. The
// migrations create the ledger and their tables in one transaction, so before
// the first one there is no table at all, and an empty ledger stands alone.
func checkInventory(i inventory) bool {
	if i.Owner != databaseOwner || i.Tables == nil || i.Applied < 0 || i.Highest != i.Applied {
		return false
	}
	if !i.Ledger {
		return i.Applied == 0 && len(i.Tables) == 0
	}
	rows, ok := i.Tables[ledgerTable]
	return ok && rows == i.Applied && (i.Applied > 0 || len(i.Tables) == 1)
}

// compare requires the recovered ledger to equal both live snapshots, the same
// tables everywhere, and each recovered row count to lie between the two live
// counts, since the portal may write while the proof runs. It reports whether
// the ledger is empty: the migration Job has not run, so only the database
// owner and an empty table set could be compared.
func compare(before, recovered, after inventory) (bool, error) {
	for _, i := range []inventory{before, recovered, after} {
		if !checkInventory(i) {
			return false, errRefused
		}
	}
	ledger := func(i inventory) [3]int64 {
		present := int64(0)
		if i.Ledger {
			present = 1
		}
		return [3]int64{present, i.Applied, i.Highest}
	}
	if ledger(recovered) != ledger(before) || ledger(recovered) != ledger(after) {
		return false, errRefused
	}
	if len(recovered.Tables) != len(before.Tables) || len(recovered.Tables) != len(after.Tables) {
		return false, errRefused
	}
	for table, rows := range recovered.Tables {
		b, inBefore := before.Tables[table]
		a, inAfter := after.Tables[table]
		if !inBefore || !inAfter || rows < min(b, a) || rows > max(b, a) {
			return false, errRefused
		}
	}
	return !recovered.Ledger || recovered.Applied == 0, nil
}

type client struct {
	ctx      context.Context
	interval time.Duration
	command  func(context.Context, []string, []byte) ([]byte, error)
}

func (k client) call(ns string, input []byte, args ...string) ([]byte, error) {
	prefix := []string{"--context", "admin@prod", "--request-timeout=30s"}
	if ns != "" {
		prefix = append(prefix, "--namespace", ns)
	}
	return k.command(k.ctx, append(prefix, args...), input)
}
func (k client) get(ns, kind, name string) (object, error) {
	b, err := k.call(ns, nil, "get", kind, name, "--ignore-not-found=true", "-o", "json")
	if err != nil {
		return nil, errRefused
	}
	if len(bytes.TrimSpace(b)) == 0 {
		return nil, nil
	}
	var o object
	if json.Unmarshal(b, &o) != nil || o == nil {
		return nil, errRefused
	}
	return o, nil
}

// verifyIsolation binds both reads to the policy created by this run. A spec
// changed and reverted in between still has a different generation.
func (k client) verifyIsolation(ns, run, uid string, expected object) error {
	policy, err := k.get(ns, "ciliumnetworkpolicies.cilium.io", isolationPolicy)
	if err != nil || !uuid.MatchString(uid) || str(policy, "metadata", "uid") != uid ||
		str(policy, "metadata", "name") != isolationPolicy || str(policy, "metadata", "namespace") != ns ||
		str(policy, "metadata", "labels", ownerKey) != run || number(policy, "metadata", "generation") != 1 ||
		value(policy, "metadata", "deletionTimestamp") != nil ||
		!reflect.DeepEqual(value(policy, "spec"), value(expected, "spec")) {
		return errRefused
	}
	return nil
}

// create never applies: a rerun cannot adopt or mutate an existing object.
func (k client) create(o object) (object, error) {
	b, err := json.Marshal(o)
	if err != nil {
		return nil, errRefused
	}
	out, err := k.call("", b, "create", "-f", "-", "-o", "json")
	if err != nil {
		return nil, errRefused
	}
	var created object
	if json.Unmarshal(out, &created) != nil || created == nil {
		return nil, errRefused
	}
	return created, nil
}
func (k client) list(ns, kind string) ([]object, error) {
	b, err := k.call(ns, nil, "get", kind, "-o", "json")
	if err != nil {
		return nil, errRefused
	}
	var list struct {
		Items []object `json:"items"`
	}
	if json.Unmarshal(b, &list) != nil || list.Items == nil {
		return nil, errRefused
	}
	return list.Items, nil
}
func (k client) pause() error {
	select {
	case <-k.ctx.Done():
		return errRefused
	case <-time.After(k.interval):
		return nil
	}
}

// inventorySQL counts rows through query_to_xml so a table the migrations have
// not created yet is simply absent, rather than a failed statement.
const inventorySQL = `BEGIN READ ONLY; SELECT json_build_object('databaseOwner',(SELECT pg_get_userbyid(datdba) FROM pg_database WHERE datname=current_database()),'ledgerPresent',to_regclass('public.portal_schema_version') IS NOT NULL,'appliedMigrations',CASE WHEN to_regclass('public.portal_schema_version') IS NULL THEN 0 ELSE (xpath('/row/n/text()',query_to_xml('SELECT count(*) AS n FROM public.portal_schema_version',false,true,'')))[1]::text::bigint END,'highestVersion',CASE WHEN to_regclass('public.portal_schema_version') IS NULL THEN 0 ELSE (xpath('/row/n/text()',query_to_xml('SELECT coalesce(max(version),0) AS n FROM public.portal_schema_version',false,true,'')))[1]::text::bigint END,'tables',(SELECT coalesce(json_object_agg(c.relname,(xpath('/row/n/text()',query_to_xml(format('SELECT count(*) AS n FROM %I.%I',n.nspname,c.relname),false,true,'')))[1]::text::bigint ORDER BY c.relname),'{}'::json) FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname='public' AND c.relkind IN ('r','p'))); COMMIT;`

func (k client) inventory(ns, primary string) (inventory, error) {
	b, err := k.portalSQL(ns, primary, inventorySQL)
	var result inventory
	if err != nil || json.Unmarshal(bytes.TrimSpace(b), &result) != nil {
		return inventory{}, errRefused
	}
	return result, nil
}

func (k client) portalSQL(ns, primary, statement string) ([]byte, error) {
	if ns == sourceNamespace {
		if !instancePattern.MatchString(primary) || (statement != inventorySQL && statement != sourceWorkFenceSQL) {
			return nil, errRefused
		}
	} else if run, ok := strings.CutPrefix(ns, restorePrefix); !ok || !digits.MatchString(run) || !restoreInstancePattern.MatchString(primary) {
		return nil, errRefused
	}
	return k.call(ns, nil, "exec", primary, "--container=postgres", "--", "psql", "--username=postgres",
		"--dbname="+databaseName, "--set=ON_ERROR_STOP=1", "--tuples-only", "--no-align", "--quiet", "--command="+statement)
}

// backup takes the fresh online backup and waits up to twenty minutes for it.
func (k client) backup(run string, s source) (receipt, error) {
	created, err := k.create(backupRequest(run))
	if err != nil || !uuid.MatchString(str(created, "metadata", "uid")) {
		return receipt{}, errRefused
	}
	uid := str(created, "metadata", "uid")
	for attempt := 0; attempt < 240; attempt++ {
		b, err := k.get(sourceNamespace, "backups.postgresql.cnpg.io", backupPrefix+run)
		if err != nil || b == nil || str(b, "metadata", "uid") != uid {
			return receipt{}, errRefused
		}
		switch str(b, "status", "phase") {
		case "completed":
			return validateBackup(b, run, uid, s.UID)
		case "", "new", "pending", "started", "running", "finalizing":
		default:
			return receipt{}, errRefused
		}
		if err = k.pause(); err != nil {
			return receipt{}, err
		}
	}
	return receipt{}, errRefused
}
func (k client) source() (source, error) {
	c, err := k.get(sourceNamespace, "clusters.postgresql.cnpg.io", clusterName)
	if err != nil {
		return source{}, err
	}
	s, err := k.get(sourceNamespace, "objectstores.barmancloud.cnpg.io", storeName)
	if err != nil {
		return source{}, err
	}
	return validateSource(c, s)
}

var instancePattern = regexp.MustCompile(`^business-site-portal-db-[1-9][0-9]*$`)

// instances returns the live primary and the instance that runs the positive
// connectivity control: a standby when there is one, since it reaches the
// primary through the same service for replication, else the primary itself.
func (k client) instances() (string, string, error) {
	c, err := k.get(sourceNamespace, "clusters.postgresql.cnpg.io", clusterName)
	if err != nil || c == nil {
		return "", "", errRefused
	}
	primary := str(c, "status", "currentPrimary")
	names, _ := value(c, "status", "instanceNames").([]any)
	if !instancePattern.MatchString(primary) || len(names) == 0 {
		return "", "", errRefused
	}
	peer := primary
	for _, item := range names {
		name, _ := item.(string)
		if !instancePattern.MatchString(name) {
			return "", "", errRefused
		}
		if name != primary {
			peer = name
		}
	}
	return primary, peer, nil
}

// psql runs one statement on a live instance's local socket and returns its
// unaligned, tuples-only output.
func (k client) psql(instance, statement string) (string, error) {
	if !instancePattern.MatchString(instance) {
		return "", errRefused
	}
	out, err := k.call(sourceNamespace, nil, "exec", instance, "--container=postgres", "--", "psql", "--username=postgres", "--dbname=postgres", "--set=ON_ERROR_STOP=1", "--tuples-only", "--no-align", "--quiet", "--command="+statement)
	if err != nil {
		return "", errRefused
	}
	return strings.TrimSpace(string(out)), nil
}

// archiveSnapshot completes the WAL segment that holds every commit up to the
// live snapshot and waits up to five minutes for the archiver to report it, so
// the restore replays at least that far.
func (k client) archiveSnapshot(primary string) error {
	segment, err := k.psql(primary, "SELECT pg_walfile_name(pg_switch_wal());")
	if err != nil || !walPattern.MatchString(segment) {
		return errRefused
	}
	for attempt := 0; attempt < 60; attempt++ {
		archived, err := k.psql(primary, "SELECT coalesce(last_archived_wal, '') FROM pg_stat_archiver;")
		if err != nil {
			return err
		}
		// Segment names on one timeline sort in WAL order.
		if walPattern.MatchString(archived) && archived[:8] == segment[:8] && archived >= segment {
			return nil
		}
		if err = k.pause(); err != nil {
			return err
		}
	}
	return errRefused
}

func owns(o object, run string) bool {
	return o != nil && str(o, "metadata", "name") == restorePrefix+run && str(o, "metadata", "labels", ownerKey) == run && uuid.MatchString(str(o, "metadata", "uid"))
}
func cleanup(k client, run, expectedUID string) error {
	ns := restorePrefix + run
	o, err := k.get("", "namespaces", ns)
	if err != nil {
		return err
	}
	if o != nil {
		if !owns(o, run) || (expectedUID != "" && str(o, "metadata", "uid") != expectedUID) {
			return errRefused
		}
		if err = k.deleteRestoreNamespace(ns, str(o, "metadata", "uid")); err != nil {
			return err
		}
	}
	// Namespace deletion includes the policy, Secret copy, ObjectStore,
	// Cluster and claim. Wait for every backing volume to be reclaimed too.
	for attempt := 0; attempt < 120; attempt++ {
		remaining, err := k.restoreVolumesRemaining(ns)
		if err != nil {
			return err
		}
		if !remaining {
			remainingNS, err := k.get("", "namespaces", ns)
			if err != nil || remainingNS != nil {
				return errRefused
			}
			return nil
		}
		if err = k.pause(); err != nil {
			return err
		}
	}
	return errRefused
}

func (k client) deleteRestoreNamespace(namespace, uid string) error {
	if err := k.deleteRestoreObject("/api/v1/namespaces/"+namespace, uid); err != nil {
		return err
	}
	if _, err := k.call("", nil, "wait", "--for=delete", "namespace/"+namespace, "--timeout=10m"); err != nil {
		return errRefused
	}
	return nil
}

func (k client) deleteRestoreObject(apiPath, uid string) error {
	// Raw DELETE carries the recorded UID precondition, even if the name was reused.
	body, _ := json.Marshal(object{"apiVersion": "v1", "kind": "DeleteOptions", "preconditions": object{"uid": uid}, "propagationPolicy": "Foreground"})
	if _, err := k.call("", body, "delete", "--raw="+apiPath, "-f", "-"); err != nil {
		return errRefused
	}
	return nil
}

func (k client) restoreVolumesRemaining(namespace string) (bool, error) {
	volumes, err := k.list("", "persistentvolumes")
	if err != nil {
		return false, err
	}
	found := false
	for _, volume := range volumes {
		if str(volume, "spec", "claimRef", "namespace") != namespace {
			continue
		}
		if str(volume, "spec", "persistentVolumeReclaimPolicy") != "Delete" {
			return false, errRefused
		}
		found = true
	}
	return found, nil
}

// refusal names the phase a proof stopped in. It never carries a value read
// from the cluster, so it is safe to print in a public log.
type refusal struct{ phase string }

func (r refusal) Error() string { return "refused in phase " + r.phase }

// because appends the name of the check that failed, when that check has one.
func (r refusal) because(err error) refusal {
	var cause refusal
	if errors.As(err, &cause) {
		r.phase += "/" + cause.phase
	}
	return r
}

// refuseObject names the object that stopped a check. A read that failed says
// nothing about the object, so it gets a name of its own.
func refuseObject(name string, readErr error) refusal {
	if readErr != nil {
		name += "-read"
	}
	return refusal{name}
}

func prove(k client, run, sha string) (result object, err error) {
	phase := "preflight"
	// Registered first, so it runs after cleanup and reports a cleanup failure.
	defer func() {
		if err != nil {
			result, err = nil, refusal{phase}
		}
	}()
	ns := restorePrefix + run
	existing, err := k.get("", "namespaces", ns)
	if err != nil || existing != nil {
		return nil, errRefused
	}
	state, err := k.source()
	if err != nil {
		return nil, err
	}
	phase = "backup"
	backup, err := k.backup(run, state)
	if err != nil {
		return nil, err
	}
	if stateAfterBackup, err := k.source(); err != nil || stateAfterBackup != state {
		return nil, errRefused
	}
	phase = "live-snapshot"
	primary, _, err := k.instances()
	if err != nil {
		return nil, err
	}
	before, err := k.inventory(sourceNamespace, primary)
	if err != nil {
		return nil, err
	}
	if err = k.archiveSnapshot(primary); err != nil {
		return nil, err
	}
	var workFence int64
	if before.Highest >= workLeaseSchemaVersion {
		phase = "work-lease-source"
		workFence, err = k.readWorkFence(primary)
		if err != nil {
			return nil, err
		}
	}
	phase = "namespace"
	items := resources(run, state, backup.BackupID)
	if _, err = k.create(items[0]); err != nil {
		return nil, errRefused
	}
	created, err := k.get("", "namespaces", ns)
	if err != nil || !owns(created, run) {
		return nil, errRefused
	}
	nsUID := str(created, "metadata", "uid")
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
		defer cancel()
		cleanupClient := k
		cleanupClient.ctx = ctx
		if cleanup(cleanupClient, run, nsUID) != nil {
			phase = "cleanup"
			result, err = nil, errRefused
		}
	}()
	phase = "isolation-policy"
	policy, err := k.create(items[1])
	if err != nil {
		return nil, errRefused
	}
	policyUID := str(policy, "metadata", "uid")
	if err = k.verifyIsolation(ns, run, policyUID, items[1]); err != nil {
		return nil, errRefused
	}
	phase = "credential"
	secrets, err := k.list(ns, "secrets")
	if err != nil || len(secrets) != 0 {
		return nil, errRefused
	}
	secret, err := k.get(sourceNamespace, "secrets", credential)
	if err != nil || secret == nil || str(secret, "metadata", "name") != credential {
		return nil, errRefused
	}
	data, _ := value(secret, "data").(map[string]any)
	if len(data) != 3 {
		return nil, errRefused
	}
	for _, key := range []string{"ACCESS_KEY_ID", "SECRET_ACCESS_KEY", "REGION"} {
		if v, ok := data[key].(string); !ok || v == "" {
			return nil, errRefused
		}
	}
	// No value or Secret body reaches stdout, stderr or the proof receipt.
	if _, err = k.create(object{"apiVersion": "v1", "kind": "Secret", "metadata": metadata(credential, ns, run), "type": "Opaque", "data": data}); err != nil {
		return nil, errRefused
	}
	phase = "restore"
	for _, item := range items[2:] {
		if _, err = k.create(item); err != nil {
			return nil, errRefused
		}
	}
	if _, err = k.call(ns, nil, "wait", "--for=condition=Ready", "cluster.postgresql.cnpg.io/restore", "--timeout=30m"); err != nil {
		return nil, errRefused
	}
	restored, err := k.get(ns, "clusters.postgresql.cnpg.io", "restore")
	if err != nil || restored == nil || number(restored, "status", "readyInstances") != 1 || !ready(restored, "Ready") || value(restored, "spec", "plugins") != nil || str(restored, "spec", "bootstrap", "recovery", "recoveryTarget", "backupID") != backup.BackupID {
		return nil, errRefused
	}
	phase = "isolation"
	// Positive control: the live service answers an allowed client right
	// before the restore's probe, so its silence there is the deny rule.
	_, peer, err := k.instances()
	if err != nil {
		return nil, err
	}
	if _, err = k.call(sourceNamespace, nil, "exec", peer, "--container=postgres", "--", "pg_isready", "--host="+liveService, "--port=5432", "--timeout=3", "--quiet"); err != nil {
		return nil, errRefused
	}
	// Resolve the live service first and prove the probe works locally. Only
	// PostgreSQL's no-response result satisfies the negative connectivity check.
	const isolationProbe = `set -eu; pg_isready -h 127.0.0.1 -p 5432 -t 3 >/dev/null; getent ahostsv4 ` + liveService + ` >/dev/null; set +e; pg_isready -h ` + liveService + ` -p 5432 -t 3 >/dev/null; rc=$?; test "$rc" -eq 2`
	if _, err = k.call(ns, nil, "exec", str(restored, "status", "currentPrimary"), "--container=postgres", "--", "sh", "-c", isolationProbe); err != nil {
		return nil, errRefused
	}
	phase = "aggregates"
	recovered, err := k.inventory(ns, str(restored, "status", "currentPrimary"))
	if err != nil {
		return nil, err
	}
	if stateAfter, err := k.source(); err != nil || stateAfter != state {
		return nil, errRefused
	}
	primary, _, err = k.instances()
	if err != nil {
		return nil, err
	}
	after, err := k.inventory(sourceNamespace, primary)
	if err != nil {
		return nil, err
	}
	empty, err := compare(before, recovered, after)
	if err != nil {
		return nil, err
	}
	phase = "isolation-policy"
	if err = k.verifyIsolation(ns, run, policyUID, items[1]); err != nil {
		return nil, errRefused
	}
	leaseRecoveryVerified := false
	if recovered.Highest >= workLeaseSchemaVersion {
		phase = "work-lease-recovery"
		if err = k.proveWorkLeaseRecovery(run, str(restored, "status", "currentPrimary"), workFence); err != nil {
			return nil, err
		}
		if verified, err := k.source(); err != nil || verified != state {
			return nil, errRefused
		}
		leaseRecoveryVerified = true
	}
	result = object{"sourceSHA": sha, "workLeaseRecoveryVerified": leaseRecoveryVerified, "backupTaken": true, "restoreCompleted": true, "isolationProven": true, "isolationPolicyVerified": true, "aggregatesMatched": true, "cleanupVerified": true, "productionClusterStable": true, "backupName": backup.Name, "backupID": backup.BackupID, "endWal": backup.EndWAL, "ledgerEmpty": empty, "recovered": recovered}
	if empty {
		result["note"] = "The migration ledger is empty: the portal migration Job has not run yet, so no migrated schema was compared. The proof compared the database owner and an empty table set."
	}
	return result, nil
}

func invocation(env func(string) string) (string, string, error) {
	run, sha := env("GITHUB_RUN_ID"), env("GITHUB_SHA")
	if env("GITHUB_REPOSITORY") != "devantler-tech/platform" || env("GITHUB_EVENT_NAME") != "workflow_dispatch" || env("GITHUB_REF") != "refs/heads/main" || env("GITHUB_RUN_ATTEMPT") != "1" || env("PORTAL_RESTORE_CONFIRM") != "verify-portal-db-restore" || !digits.MatchString(run) || !commit.MatchString(sha) {
		return "", "", errRefused
	}
	return run, sha, nil
}
func main() {
	stage := "invocation"
	err := func() error {
		run, sha, err := invocation(os.Getenv)
		if err != nil {
			return err
		}
		mode := "prove"
		switch {
		case len(os.Args) == 2 && os.Args[1] == "--import-paired-fixture":
			mode = "import-paired-fixture"
		case len(os.Args) == 2 && (os.Args[1] == "--run-paired-replay" || os.Args[1] == "--run-paired-fixture-replay"):
			mode = os.Args[1][2:]
		case len(os.Args) == 2 && (os.Args[1] == "--create-paired-namespace" || os.Args[1] == "--install-paired-hold"):
			mode = os.Args[1][2:]
		case len(os.Args) == 2 && (os.Args[1] == "--plan-paired-fixture-databases" || os.Args[1] == "--create-paired-fixture-databases"):
			mode = os.Args[1][2:]
		case len(os.Args) == 1:
		case len(os.Args) == 2:
			switch os.Args[1] {
			case "--cleanup", "--plan-paired-hold", "--plan-paired-reader", "--bind-paired-restore", "--plan-paired-replay-job", "--plan-paired-replay-network", "--verify-paired-replay", "--verify-paired-publication":
				mode = os.Args[1][2:]
			case "--cleanup-paired":
				mode = "cleanup-paired"
			case "--plan-paired-fixture-identity":
				mode = "plan-paired-fixture-identity"
			case "--seed-paired-fixture-users":
				mode = "seed-paired-fixture-users"
			case "--plan-paired-fixture-portal-data":
				mode = "plan-paired-fixture-portal-data"
			case "--prepare-paired-fixture-dex-client":
				mode = "prepare-paired-fixture-dex-client"
			case "--prepare-paired-fixture-guard", "--plan-paired-fixture-guard-edge", "--plan-paired-fixture-guard-denylist",
				"--prepare-paired-fixture-replay", "--prepare-paired-fixture-journal", "--verify-paired-fixture-journal-custody",
				"--prepare-paired-fixture-issued-journal", "--verify-paired-fixture-capacity",
				"--verify-paired-fixture-journal-reader",
				"--verify-paired-fixture-removal", "--verify-paired-fixture-entry-hold",
				"--verify-paired-fixture-post-replay-hold", "--replay-paired-fixture-removal", "--plan-paired-fixture-sign-in",
				"--probe-paired-fixture-sign-in", "--verify-paired-fixture-sign-in", "--rehearse-paired-fixture-removal":
				mode = os.Args[1][2:]
			case "--retire-paired-fixture-bootstrap":
				mode = "retire-paired-fixture-bootstrap"
			case "--stage-paired-fixture-import":
				mode = "stage-paired-fixture-import"
			case "--start-paired-fixture-identity":
				mode = "start-paired-fixture-identity"
			case "--start-paired-fixture-guard":
				mode = "start-paired-fixture-guard"
			case "--start-paired-fixture-broker":
				mode = "start-paired-fixture-broker"
			case "--start-paired-fixture-portal":
				mode = "start-paired-fixture-portal"
			case "--start-paired-fixture-gateway":
				mode = "start-paired-fixture-gateway"
			default:
				return errRefused
			}
		default:
			return errRefused
		}
		ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer cancel()
		k := client{ctx: ctx, interval: 5 * time.Second, command: func(ctx context.Context, args []string, input []byte) ([]byte, error) {
			cmd := exec.CommandContext(ctx, "kubectl", args...)
			cmd.Stdin = bytes.NewReader(input)
			cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME")}
			// stderr may contain source content, endpoint details or credentials.
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			out, err := cmd.Output()
			if err != nil || len(out) > 4*1024*1024 {
				return nil, errRefused
			}
			return out, nil
		}}
		stage = mode
		switch mode {
		case "verify-paired-fixture-capacity":
			capacity, err := k.verifyPairedFixtureCapacity(run, os.Getenv("PORTAL_PAIRED_POSTGRES_IMAGE"))
			if err != nil {
				return err
			}
			return json.NewEncoder(os.Stdout).Encode(capacity)
		case "probe-paired-fixture-sign-in":
			podUID := os.Getenv("FIXTURE_POD_UID")
			if !uuid.MatchString(podUID) {
				return refusal{"fixture-sign-in-pod-uid"}
			}
			inputs, err := os.OpenRoot(restoredSignInMount)
			if err != nil {
				return refusal{"fixture-sign-in-mount"}
			}
			defer func() { _ = inputs.Close() }()
			if err := runRestoredSignInProbe(ctx, run, inputs); err != nil {
				return err
			}
			return json.NewEncoder(os.Stdout).Encode(restoredSignInSuccess(run, sha, podUID))
		case "verify-paired-fixture-entry-hold":
			var input pairedFixtureHeldEntryInput
			if !readPairedRestoreInput(os.Stdin, &input) {
				return errRefused
			}
			archives, err := openBoundPairedFixtureArchives(run, input.Import)
			if err != nil {
				return refusal{"fixture-entry-source"}
			}
			if archives.Close() != nil {
				return refusal{"fixture-entry-source"}
			}
			policyUID, err := k.verifyPairedFixtureEntryHold(run, input)
			if err != nil {
				return err
			}
			return json.NewEncoder(os.Stdout).Encode(object{"fixtureIngressDenied": true, "probePolicyUid": policyUID})
		case "verify-paired-fixture-journal-custody":
			_, err := k.readPairedFixtureJournalCustody(run, os.Getenv("PORTAL_PAIRED_JOURNAL_BUCKET_SCOPE"), os.Getenv("PORTAL_PAIRED_JOURNAL_CONTROL_SCOPE"))
			return err
		case "verify-paired-fixture-journal-reader":
			var proof struct {
				Import       pairedFixtureImportReceipt `json:"import"`
				JournalScope string                     `json:"journalScopeSha256"`
			}
			if !readPairedRestoreInput(os.Stdin, &proof) {
				return errRefused
			}
			archives, runner, err := openBoundPairedFixtureReplayRoots(run, proof.Import)
			if err != nil {
				return err
			}
			defer func() { _ = archives.Close() }()
			defer func() { _ = runner.Close() }()
			journal, control, err := readPairedFixtureJournalReader(runner, run, proof.JournalScope, os.Getenv("PORTAL_PAIRED_JOURNAL_CONTROL_SCOPE"))
			if err != nil {
				return err
			}
			return probePairedFixtureJournalReader(ctx, journal, control)
		case "prepare-paired-fixture-journal", "prepare-paired-fixture-issued-journal":
			var imported pairedFixtureImportReceipt
			var custody pairedFixtureJournalCustody
			var err error
			journal := os.Getenv("PORTAL_PAIRED_JOURNAL_BUCKET_SCOPE")
			control := os.Getenv("PORTAL_PAIRED_JOURNAL_CONTROL_SCOPE")
			if mode == "prepare-paired-fixture-issued-journal" {
				imported, custody, err = readPairedFixtureIssuedJournal(os.Stdin, run, sha, journal, control, time.Now())
				if err != nil {
					return err
				}
			} else if !readPairedRestoreInput(os.Stdin, &imported) {
				return errRefused
			}
			archives, runner, err := openBoundPairedFixtureReplayRoots(run, imported)
			if err != nil {
				return err
			}
			defer func() { _ = archives.Close() }()
			defer func() { _ = runner.Close() }()
			if mode == "prepare-paired-fixture-journal" {
				custody, err = k.readPairedFixtureJournalCustody(run, journal, control)
				if err != nil {
					return err
				}
			}
			scope := pairedPolicyDigest([]byte(custody.Account + "/" + custody.Bucket + "/" + pairedRestoreNamespace + run))
			if err := writePairedFixtureJournalInputs(archives, runner, imported.Source, custody, scope); err != nil {
				return err
			}
			return json.NewEncoder(os.Stdout).Encode(object{"journalScopeSha256": scope})
		case "replay-paired-fixture-removal", "rehearse-paired-fixture-removal":
			var input pairedFixtureReplaySequenceInput
			if !readPairedRestoreInput(os.Stdin, &input) {
				return errRefused
			}
			archives, runner, err := openBoundPairedFixtureReplayRoots(run, input.Entry.Import)
			if err != nil {
				return err
			}
			defer func() { _ = archives.Close() }()
			defer func() { _ = runner.Close() }()
			if mode == "rehearse-paired-fixture-removal" {
				program, err := restoredSignInSelfExecutable(sha)
				if err != nil {
					return err
				}
				result, err := k.rehearsePairedFixtureRemoval(run, sha, runtime.GOARCH, input, archives, runner, program)
				if err != nil {
					return err
				}
				return json.NewEncoder(os.Stdout).Encode(result)
			}
			result, err := k.replayPairedFixtureRemoval(run, input, archives, runner)
			if err != nil {
				return err
			}
			return json.NewEncoder(os.Stdout).Encode(result)
		case "verify-paired-fixture-post-replay-hold", "plan-paired-fixture-sign-in", "verify-paired-fixture-sign-in":
			var input pairedFixturePostReplayEntryInput
			if !readPairedRestoreInput(os.Stdin, &input) {
				return errRefused
			}
			archives, err := openBoundPairedFixtureArchives(run, input.Removal.Import)
			if err != nil {
				return refusal{"fixture-post-replay-source"}
			}
			defer func() { _ = archives.Close() }()
			if mode == "verify-paired-fixture-sign-in" {
				program, err := restoredSignInSelfExecutable(sha)
				if err != nil {
					return err
				}
				result, err := k.verifyRestoredFixtureSignIn(run, sha, runtime.GOARCH, input, archives, program)
				if err != nil {
					return err
				}
				return json.NewEncoder(os.Stdout).Encode(result)
			}
			if mode == "plan-paired-fixture-sign-in" {
				plan, err := k.planRestoredFixtureSignIn(run, sha, runtime.GOARCH, input, archives)
				if err != nil {
					return err
				}
				return json.NewEncoder(os.Stdout).Encode(plan)
			}
			if err := k.verifyPairedFixturePostReplayHold(run, input, archives); err != nil {
				return err
			}
			return json.NewEncoder(os.Stdout).Encode(object{"receipt": input.Removal.Receipt, "fixtureIngressDenied": true})
		case "verify-paired-fixture-removal":
			var input pairedFixtureRemovalInput
			if !readPairedRestoreInput(os.Stdin, &input) {
				return errRefused
			}
			archives, err := openBoundPairedFixtureArchives(run, input.Import)
			if err != nil {
				return refusal{"fixture-removal-source"}
			}
			defer func() { _ = archives.Close() }()
			if err := k.verifyPairedFixtureRemoval(run, input, archives); err != nil {
				return err
			}
			return json.NewEncoder(os.Stdout).Encode(object{"receipt": input.Receipt, "portalReadbackVerified": true})
		case "prepare-paired-fixture-replay":
			var input pairedFixtureReplayPrepareInput
			if !readPairedRestoreInput(os.Stdin, &input) {
				return errRefused
			}
			archives, runner, err := openBoundPairedFixtureReplayRoots(run, input.Import)
			if err != nil {
				return err
			}
			defer func() { _ = archives.Close() }()
			defer func() { _ = runner.Close() }()
			launch, err := k.preparePairedFixtureReplay(run, input, archives, runner)
			if err != nil {
				return err
			}
			return json.NewEncoder(os.Stdout).Encode(launch)
		case "start-paired-fixture-identity":
			var imported pairedFixtureImportReceipt
			if !readPairedRestoreInput(os.Stdin, &imported) {
				return errRefused
			}
			root, err := openBoundPairedFixtureArchives(run, imported)
			if err != nil {
				return refusal{"fixture-identity-start-source"}
			}
			defer func() { _ = root.Close() }()
			material, err := readPairedFixtureIdentityMaterial(root, run)
			if err != nil {
				return err
			}
			started, err := k.startPairedFixtureIdentity(run, imported, material)
			if err != nil {
				return err
			}
			return json.NewEncoder(os.Stdout).Encode(started)
		case "start-paired-fixture-guard", "start-paired-fixture-broker":
			var input pairedFixtureIdentityInput
			if !readPairedRestoreInput(os.Stdin, &input) {
				return errRefused
			}
			root, err := openBoundPairedFixtureArchives(run, input.Import)
			if err != nil {
				return refusal{"fixture-held-identity-source"}
			}
			defer func() { _ = root.Close() }()
			if mode == "start-paired-fixture-guard" {
				started, err := k.startPairedFixtureGuard(run, input, root)
				if err != nil {
					return err
				}
				return json.NewEncoder(os.Stdout).Encode(started)
			}
			started, err := k.startPairedFixtureBroker(run, input, root)
			if err != nil {
				return err
			}
			return json.NewEncoder(os.Stdout).Encode(started)
		case "start-paired-fixture-portal":
			var input pairedFixturePortalInput
			if !readPairedRestoreInput(os.Stdin, &input) {
				return errRefused
			}
			root, err := openBoundPairedFixtureArchives(run, input.Import)
			if err != nil {
				return refusal{"fixture-portal-start-source"}
			}
			if root.Close() != nil {
				return refusal{"fixture-portal-start-source"}
			}
			started, err := k.startPairedFixturePortal(run, input)
			if err != nil {
				return err
			}
			return json.NewEncoder(os.Stdout).Encode(started)
		case "start-paired-fixture-gateway":
			var input pairedFixtureGatewayInput
			if !readPairedRestoreInput(os.Stdin, &input) {
				return errRefused
			}
			root, err := openBoundPairedFixtureArchives(run, input.Import)
			if err != nil {
				return refusal{"fixture-gateway-start-source"}
			}
			if root.Close() != nil {
				return refusal{"fixture-gateway-start-source"}
			}
			started, err := k.startPairedFixtureGateway(run, input)
			if err != nil {
				return err
			}
			return json.NewEncoder(os.Stdout).Encode(started)
		case "stage-paired-fixture-import":
			authority, err := readPairedRestoreAuthority(os.Stdin)
			if err != nil || authority.NamespaceUID != os.Getenv("PORTAL_PAIRED_NAMESPACE_UID") {
				return errRefused
			}
			directory := os.Getenv("RUNNER_TEMP")
			receipt, err := readPairedFixtureStage(directory, run, os.Getenv("PORTAL_PAIRED_RELEASE_SOURCE"), os.Getenv("PORTAL_PAIRED_RELEASE_VERSION"))
			if err != nil {
				return err
			}
			imported, err := k.stagePairedFixtureImport(run, filepath.Join(directory, pairedFixtureArchiveDirectory), authority, receipt)
			if err != nil {
				return err
			}
			return json.NewEncoder(os.Stdout).Encode(imported)
		case "plan-paired-fixture-guard-edge":
			return json.NewEncoder(os.Stdout).Encode(object{"image": pairedFixtureGatewayImage, "config": pairedFixtureSourceGuardEdgeConfig(run)})
		case "plan-paired-fixture-guard-denylist":
			var address string
			if !readPairedRestoreInput(os.Stdin, &address) {
				return errRefused
			}
			denylist, err := pairedFixtureGuardDenylist(address)
			if err != nil {
				return err
			}
			_, err = fmt.Fprintln(os.Stdout, denylist)
			return err
		case "prepare-paired-fixture-dex-client", "prepare-paired-fixture-guard", "retire-paired-fixture-bootstrap", "seed-paired-fixture-users":
			directory := os.Getenv("RUNNER_TEMP")
			source, err := newPairedFixtureProvider(run, filepath.Join(directory, "paired-fixture-seed"))
			if err != nil {
				return err
			}
			sourceContext, stop := context.WithTimeout(ctx, time.Minute)
			defer stop()
			switch mode {
			case "prepare-paired-fixture-dex-client":
				return writePairedFixtureDexCredential(directory, func() (pairedFixtureDexCredentials, error) {
					return source.provisionDexClient(sourceContext, run)
				})
			case "prepare-paired-fixture-guard":
				users, err := readPairedFixtureUsers(run, os.Stdin)
				if err != nil {
					return err
				}
				material, err := source.provisionGrantGuard(sourceContext, run, os.Getenv("PORTAL_PAIRED_FIXTURE_INSTANCE"), users.Organization, users.Users[1].ID)
				if err != nil {
					return err
				}
				return json.NewEncoder(os.Stdout).Encode(material)
			case "retire-paired-fixture-bootstrap":
				return source.retireBootstrap(sourceContext, run)
			default:
				users, err := source.seed(sourceContext, run)
				if err != nil {
					return err
				}
				return json.NewEncoder(os.Stdout).Encode(users)
			}
		case "plan-paired-fixture-portal-data":
			plan, err := planPairedFixturePortal(run, os.Stdin)
			if err != nil {
				return err
			}
			return json.NewEncoder(os.Stdout).Encode(plan)
		case "plan-paired-fixture-identity":
			authority, err := readPairedRestoreAuthority(os.Stdin)
			if err != nil {
				return err
			}
			binding, err := k.bindPairedRestore(run, authority)
			if err != nil {
				return err
			}
			service, err := k.get(pairedRestoreNamespace+run, "services", pairedFixtureGuardService)
			if err != nil {
				return err
			}
			route, err := readFixtureGuardRoute(service, binding)
			if err != nil {
				return err
			}
			plan, err := k.planPairedFixtureIdentity(run, authority, route.Address)
			if err != nil {
				return err
			}
			return json.NewEncoder(os.Stdout).Encode(plan)
		case "verify-paired-publication":
			verifyContext, stop := context.WithTimeout(ctx, 3*time.Minute)
			defer stop()
			result, err := verifyPairedPublication(os.Getenv("PORTAL_PAIRED_RELEASE_VERSION"), os.Getenv("PORTAL_PAIRED_RELEASE_SOURCE"),
				func(endpoint string) ([]byte, error) {
					return readPairedPublicGitHub(verifyContext, endpoint)
				},
				func(args ...string) ([]byte, error) {
					return exec.CommandContext(verifyContext, "cosign", args...).Output()
				})
			if err != nil {
				return err
			}
			return json.NewEncoder(os.Stdout).Encode(result)
		case "import-paired-fixture":
			var input pairedFixtureImport
			if !readPairedRestoreInput(os.Stdin, &input) {
				return errRefused
			}
			directory := filepath.Join(os.Getenv("RUNNER_TEMP"), pairedFixtureArchiveDirectory)
			if err := k.importPairedFixture(run, directory, input); err != nil {
				return err
			}
			fmt.Println(`{"pairedFixtureImported":true}`)
			return nil
		case "run-paired-replay":
			var launch pairedReplayLaunch
			if !readPairedRestoreInput(os.Stdin, &launch) {
				return errRefused
			}
			result, err := k.runPairedReplay(run, launch)
			if err != nil {
				return err
			}
			return json.NewEncoder(os.Stdout).Encode(result)
		case "run-paired-fixture-replay":
			var launch pairedFixtureReplayLaunch
			if !readPairedRestoreInput(os.Stdin, &launch) {
				return errRefused
			}
			result, err := k.runPairedFixtureReplay(run, launch)
			if err != nil {
				return err
			}
			return json.NewEncoder(os.Stdout).Encode(result)
		case "create-paired-namespace":
			uid, err := k.createPairedNamespace(run, os.Getenv("PORTAL_PAIRED_NAMESPACE_MARKER"))
			if err != nil {
				return err
			}
			return json.NewEncoder(os.Stdout).Encode(object{"namespaceUid": uid})
		case "install-paired-hold":
			hold, err := k.installPairedHold(run, os.Getenv("PORTAL_PAIRED_NAMESPACE_UID"))
			if err != nil {
				return err
			}
			return json.NewEncoder(os.Stdout).Encode(hold)
		case "plan-paired-fixture-databases", "create-paired-fixture-databases":
			var hold pairedFixtureHold
			if !readPairedRestoreInput(os.Stdin, &hold) {
				return errRefused
			}
			image := os.Getenv("PORTAL_PAIRED_POSTGRES_IMAGE")
			if mode == "create-paired-fixture-databases" {
				authority, err := k.createPairedFixtureDatabases(run, image, hold)
				if err != nil {
					return err
				}
				return json.NewEncoder(os.Stdout).Encode(authority)
			}
			plan, err := k.planPairedFixtureDatabases(run, image, hold)
			if err != nil {
				return err
			}
			return json.NewEncoder(os.Stdout).Encode(plan)
		case "verify-paired-replay":
			proof, err := readPairedReplayProof(os.Stdin)
			if err != nil {
				return err
			}
			receipt, err := k.verifyPairedReplay(run, proof)
			if err != nil {
				return err
			}
			return json.NewEncoder(os.Stdout).Encode(object{"receipt": receipt, "verified": true})
		case "plan-paired-replay-network":
			network, err := pairedReplayNetworkPlan(run, os.Getenv("PORTAL_PAIRED_JOURNAL_ACCOUNT"))
			if err != nil {
				return err
			}
			return json.NewEncoder(os.Stdout).Encode(network)
		case "plan-paired-replay-job":
			job, err := pairedReplayJobPlan(run, os.Getenv("PORTAL_PAIRED_REPLAY_IMAGE"))
			if err != nil {
				return err
			}
			return json.NewEncoder(os.Stdout).Encode(job)
		case "bind-paired-restore":
			authority, err := readPairedRestoreAuthority(os.Stdin)
			if err != nil {
				return err
			}
			binding, err := k.bindPairedRestore(run, authority)
			if err != nil {
				return err
			}
			return json.NewEncoder(os.Stdout).Encode(binding)
		case "plan-paired-hold":
			plan, err := pairedRestoreHoldPlan(run)
			if err != nil {
				return err
			}
			return json.NewEncoder(os.Stdout).Encode(plan)
		case "plan-paired-reader":
			namespace, err := k.get("", "namespaces", pairedRestoreNamespace+run)
			if err != nil {
				return err
			}
			plan, err := pairedRestoreNamespaceReader(run, namespace)
			if err != nil {
				return err
			}
			return json.NewEncoder(os.Stdout).Encode(plan)
		case "cleanup-paired":
			uid, mark := os.Getenv("PORTAL_PAIRED_NAMESPACE_UID"), os.Getenv("PORTAL_PAIRED_NAMESPACE_MARKER")
			if mark != "" {
				err = k.cleanupPairedCreation(run, uid, mark)
			} else {
				err = k.cleanupPaired(run, uid)
			}
			if err != nil {
				return err
			}
			fmt.Println(`{"pairedCleanupVerified":true}`)
			return nil
		case "cleanup":
			if err = cleanup(k, run, ""); err != nil {
				return err
			}
			fmt.Println(`{"cleanupVerified":true}`)
			return nil
		}
		result, err := prove(k, run, sha)
		if err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(result)
	}()
	if err != nil {
		var r refusal
		if errors.As(err, &r) {
			stage += "/" + r.phase
		}
		fmt.Fprintln(os.Stderr, "Portal database restore refused (phase: "+strings.ReplaceAll(stage, "\n", "")+").")
		os.Exit(1)
	}
}

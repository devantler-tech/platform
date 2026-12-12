package main

import (
	"context"
	"encoding/json"
	"maps"
	"os"
	"reflect"
	"strings"

	"github.com/devantler-tech/platform/internal/strictjson"
)

const (
	openBaoAuditReplayJournalPrefix = "openbao-audit-replay-"
	openBaoAuditReplayJournalNS     = "longhorn-system"
)

type openBaoAuditReplayRecord struct {
	Run, Source, Executor, HelperDigest, Confirmation string
	Evidence                                          openBaoAuditReplaySource
	Assets                                            openBaoAuditReplayAssets
	Pending                                           string
	OriginalRebind                                    bool
	OriginalReturned                                  bool
	ScratchReclaim, ScratchRetired                    bool
	Finalized                                         bool
}

type openBaoAuditReplayJournal struct {
	identity benchmarkResource
	record   openBaoAuditReplayRecord
}

func (r openBaoAuditReplayRecord) valid() bool {
	member := r.Evidence.Snapshot.Pod.Name
	backupRun, exact := strings.CutPrefix(r.Evidence.Snapshot.Backup.Name, "openbao-audit-"+member+"-")
	digest, err := r.Evidence.confirmation()
	if !validBenchmarkOwner(r.Run, r.Source) || !validCorootKeeperFenceUser(r.Executor) || r.Executor == openBaoAuditVeleroActor ||
		!retentionDigest.MatchString(r.HelperDigest) || !exact || !validCanonicalRunID(backupRun) || backupRun == r.Run ||
		err != nil || digest != r.Confirmation || r.Assets == nil || r.Assets.valid(r.Run, member) != nil ||
		r.Evidence.Original.Disk.PVC.Name != "audit-"+member {
		return false
	}
	if _, err := openBaoAuditRestoreAssets(r.Run, r.Evidence.Snapshot, "docker.io/velero/velero@sha256:"+r.HelperDigest); err != nil {
		return false
	}
	if r.Pending != "" && (!openBaoAuditReplayCreator(r.Pending) || len(r.Assets) >= len(openBaoAuditReplayAssetOrder) ||
		openBaoAuditReplayAssetOrder[len(r.Assets)] != r.Pending) {
		return false
	}
	if r.OriginalRebind && r.Assets["original-claim"].UID == "" ||
		r.OriginalReturned && (!r.OriginalRebind || r.Assets["provider-attachment"].UID == "") ||
		r.ScratchReclaim && !r.OriginalReturned || r.ScratchRetired && !r.ScratchReclaim || r.Finalized && !r.ScratchRetired {
		return false
	}
	_, err = openBaoAuditOriginalClaimAsset(r.Run, r.Evidence.Original)
	return err == nil
}

func (r openBaoAuditReplayRecord) manifest() (object, error) {
	if !r.valid() {
		return nil, errOpenBaoAuditArchive
	}
	data, err := json.Marshal(r)
	if err != nil {
		return nil, errOpenBaoAuditArchive
	}
	return object{"apiVersion": "v1", "kind": "ConfigMap", "metadata": object{
		"name": openBaoAuditReplayJournalPrefix + r.Run, "namespace": openBaoAuditReplayJournalNS,
		"labels": object{openBaoAuditRestoreOwner: r.Run, "velero.io/exclude-from-backup": "true"},
	}, "data": object{"record": string(data)}}, nil
}

func readOpenBaoAuditReplayRecord(cm object, id benchmarkResource) (openBaoAuditReplayRecord, error) {
	var zero, record openBaoAuditReplayRecord
	payload := []byte(text(cm, "data", "record"))
	if !recoveredNativeObject(cm, "v1", "ConfigMap", openBaoAuditReplayJournalNS) || benchmarkIdentity(cm) != id ||
		!nativeRestoreUID(id.UID) || len(valueObject(cm, "data")) != 1 || value(cm, "metadata", "ownerReferences") != nil ||
		strictjson.Validate(payload, nil) != nil || json.Unmarshal(payload, &record) != nil || !record.valid() ||
		id.Name != openBaoAuditReplayJournalPrefix+record.Run || text(cm, "metadata", "labels", openBaoAuditRestoreOwner) != record.Run ||
		text(cm, "metadata", "labels", "velero.io/exclude-from-backup") != "true" {
		return zero, errOpenBaoAuditArchive
	}
	return record, nil
}

func createOpenBaoAuditReplayJournal(ctx context.Context, c client, record openBaoAuditReplayRecord) (openBaoAuditReplayJournal, error) {
	var zero openBaoAuditReplayJournal
	request, err := authorizeOpenBaoAuditReplay(os.Getenv)
	if c.context != "admin@prod" || !commandContextActive(ctx) || len(record.Assets) != 0 || record.Pending != "" || err != nil ||
		record.Source != os.Getenv("GITHUB_SHA") || record.Run != os.Getenv("GITHUB_RUN_ID") || record.Confirmation != request.Confirmation ||
		record.Evidence.Snapshot.Pod.Name != request.Member || record.Evidence.Snapshot.Backup.Name != "openbao-audit-"+request.Member+"-"+request.BackupRun {
		return zero, errOpenBaoAuditArchive
	}
	manifest, err := record.manifest()
	if err != nil {
		return zero, err
	}
	prior, err := c.get(ctx, "configmap", openBaoAuditReplayJournalNS, text(manifest, "metadata", "name"), true)
	if err != nil || prior != nil {
		return zero, errOpenBaoAuditArchive
	}
	created, err := c.create(ctx, record.Source, manifest)
	if err != nil {
		return zero, errOpenBaoAuditArchive
	}
	j := openBaoAuditReplayJournal{identity: benchmarkIdentity(created), record: record}
	if _, err := j.readback(ctx, c); err != nil {
		return zero, err
	}
	return j, nil
}

func (j openBaoAuditReplayJournal) readback(ctx context.Context, c client) (object, error) {
	cm, err := c.get(ctx, "configmap", j.identity.Namespace, j.identity.Name, false)
	if err != nil {
		return nil, errOpenBaoAuditArchive
	}
	verified, err := readOpenBaoAuditReplayRecord(cm, j.identity)
	if err != nil || !reflect.DeepEqual(verified, j.record) {
		return nil, errOpenBaoAuditArchive
	}
	return cm, nil
}

func (j *openBaoAuditReplayJournal) recordAsset(ctx context.Context, c client, role string, id benchmarkResource) error {
	return j.recordAssetFrom(ctx, c, role, id, j.record.Source)
}

func (j *openBaoAuditReplayJournal) recordAssetFrom(ctx context.Context, c client, role string, id benchmarkResource, source string) error {
	if id.UID == j.identity.UID || openBaoAuditReplayCreator(role) && j.record.Pending != role ||
		!openBaoAuditReplayCreator(role) && j.record.Pending != "" {
		return errOpenBaoAuditArchive
	}
	next := j.record
	next.Assets = maps.Clone(j.record.Assets)
	if err := next.Assets.record(next.Run, next.Evidence.Snapshot.Pod.Name, role, id); err != nil {
		return err
	}
	next.Pending = ""
	return j.saveFrom(ctx, c, source, next)
}

func openBaoAuditReplayCreator(role string) bool {
	switch role {
	case "policy", "binding", "namespace", "network", "restore-claim", "modifiers", "restore", "original-claim", "comparator":
		return true
	}
	return false
}

func (j *openBaoAuditReplayJournal) reserveAsset(ctx context.Context, c client, role string) error {
	if j.record.Pending != "" || role == "" {
		return errOpenBaoAuditArchive
	}
	next := j.record
	next.Pending = role
	return j.save(ctx, c, next)
}

func (j *openBaoAuditReplayJournal) save(ctx context.Context, c client, record openBaoAuditReplayRecord) error {
	return j.saveFrom(ctx, c, record.Source, record)
}

func (j *openBaoAuditReplayJournal) saveFrom(ctx context.Context, c client, source string, record openBaoAuditReplayRecord) error {
	if c.context != "admin@prod" || !record.valid() {
		return errOpenBaoAuditArchive
	}
	before, err := j.readback(ctx, c)
	if err != nil {
		return err
	}
	payload, err := json.Marshal(record)
	if err != nil || sourceCurrent(ctx, c.run, source) != nil {
		return errOpenBaoAuditArchive
	}
	if err := c.patch(ctx, "configmap", j.identity.Namespace, before, object{
		"op": "replace", "path": "/data/record", "value": string(payload),
	}); err != nil {
		return errOpenBaoAuditArchive
	}
	next := openBaoAuditReplayJournal{identity: j.identity, record: record}
	if _, err := next.readback(ctx, c); err != nil {
		return err
	}
	*j = next
	return nil
}

type openBaoAuditReplayAssets map[string]benchmarkResource

var openBaoAuditReplayAssetOrder = [...]string{
	"policy", "binding", "namespace", "network", "restore-claim", "modifiers", "restore", "restore-reader",
	"restored-pv", "restored-volume", "original-claim", "comparator", "provider-attachment",
}

func (a openBaoAuditReplayAssets) record(run, member, name string, id benchmarkResource) error {
	if a == nil || len(a) >= len(openBaoAuditReplayAssetOrder) || openBaoAuditReplayAssetOrder[len(a)] != name ||
		a.valid(run, member) != nil || !a.identityMatches(run, member, name, id) {
		return errOpenBaoAuditArchive
	}
	for _, other := range a {
		if other.UID == id.UID {
			return errOpenBaoAuditArchive
		}
	}
	a[name] = id
	return nil
}

// Every interrupted allocation must be a prefix of the guarded operations.
// Recovery may record the reader and its backend only through the original
// Restore and claim identities, never by name alone.
func (a openBaoAuditReplayAssets) valid(run, member string) error {
	if !validCanonicalRunID(run) || !knownOpenBaoMember(member) || len(a) > len(openBaoAuditReplayAssetOrder) {
		return errOpenBaoAuditArchive
	}
	seen := make(map[string]bool, len(a))
	for _, role := range openBaoAuditReplayAssetOrder[:len(a)] {
		id := a[role]
		if seen[id.UID] || !a.identityMatches(run, member, role, id) {
			return errOpenBaoAuditArchive
		}
		seen[id.UID] = true
	}
	return nil
}

func (a openBaoAuditReplayAssets) identityMatches(run, member, role string, id benchmarkResource) bool {
	namespace := openBaoAuditRestoreNamespacePrefix + run
	name, ns := namespace, ""
	switch role {
	case "namespace", "policy", "binding":
	case "network":
		ns = namespace
	case "restore-claim":
		name, ns = openBaoAuditRestoreClaim, namespace
	case "modifiers":
		name, ns = namespace+"-modifiers", "velero"
	case "restore":
		ns = "velero"
	case "restore-reader":
		name, ns = member, namespace
	case "restored-pv", "restored-volume":
		claim := a["restore-claim"]
		if !stageResourceMatches(claim, openBaoAuditRestoreClaim, namespace) {
			return false
		}
		name = "pvc-" + claim.UID
		if role == "restored-volume" {
			ns = "longhorn-system"
		}
	case "original-claim":
		name, ns = openBaoAuditOriginalClaim, namespace
	case "comparator":
		name, ns = openBaoAuditCompareName, namespace
	case "provider-attachment":
		if !strings.HasPrefix(id.Name, "csi-") || !kubeName.MatchString(id.Name) {
			return false
		}
		name = id.Name
	default:
		return false
	}
	return stageResourceMatches(id, name, ns) && nativeRestoreUID(id.UID)
}

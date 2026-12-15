package main

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/devantler-tech/platform/internal/namespaceinventory"
	"github.com/devantler-tech/platform/internal/strictjson"
)

const (
	kubescapeReplayJournalNamespace = "longhorn-system"
	kubescapeReplayJournalPrefix    = "kubescape-replay-attempt-"
	kubescapeReplayRestoreOperation = namespaceinventory.KubescapeReplayOperation
)

var errKubescapeReplayJournal = errors.New("the isolated Kubescape recovery journal is unverified")

var kubescapeReplayRoles = [...]string{"policy", "binding", "namespace", "network", "witness", "claim", "modifiers", "restore"}

type kubescapeReplayAsset struct {
	resource string
	manifest object
}

type kubescapeReplayRecord struct {
	Request    kubescapeReplayRequest
	Archive    kubescapeQualifiedArchive
	Runtime    nativeRestoreVeleroEpoch
	Storage    cnpgStorageEnvironment
	Executor   string
	Pending    string
	PendingAt  string `json:",omitempty"`
	Assets     []benchmarkResource
	Attachment *kubescapeReplayAttachment `json:",omitempty"`
	Result     *benchmarkResource         `json:",omitempty"`
	Failure    *kubescapeReplayFailure    `json:",omitempty"`
	Retirement string                     `json:",omitempty"`
	Recovery   *kubescapeReplayExecution  `json:",omitempty"`
}

type kubescapeReplayJournal struct {
	ID        benchmarkResource
	Record    kubescapeReplayRecord
	recoverer kubescapeReplayExecution
}

type kubescapeReplayExecution struct {
	Run, Source, PlatformDigest, JournalUID string
}

func (j kubescapeReplayJournal) execution() (kubescapeReplayExecution, error) {
	request := j.Record.Request
	if j.Record.Recovery == nil && j.recoverer == (kubescapeReplayExecution{}) {
		return kubescapeReplayExecution{
			Run: request.Run, Source: request.Source, PlatformDigest: request.PlatformDigest, JournalUID: j.ID.UID,
		}, nil
	}
	if j.Record.Recovery == nil || *j.Record.Recovery != j.recoverer || j.recoverer.JournalUID != j.ID.UID {
		return kubescapeReplayExecution{}, errKubescapeReplayJournal
	}
	return j.recoverer, nil
}

func kubescapeReplayAssetList(assets kubescapeReplayAssets, policyUID string) [len(kubescapeReplayRoles)]kubescapeReplayAsset {
	return [...]kubescapeReplayAsset{
		{keeperPolicyKind, assets.Policy},
		{keeperBindingKind, assets.admissionBinding(policyUID)},
		{"namespace", assets.Restore.namespace},
		{"ciliumnetworkpolicies.cilium.io", assets.Restore.network},
		{"configmap", assets.Witness},
		{"persistentvolumeclaim", assets.Restore.claim},
		{"configmap", assets.Restore.modifiers},
		{"restores.velero.io", assets.Restore.restore},
	}
}

func (r kubescapeReplayRecord) asset(role string) benchmarkResource {
	i := slices.Index(kubescapeReplayRoles[:], role)
	if i < 0 || i >= len(r.Assets) {
		return benchmarkResource{}
	}
	return r.Assets[i]
}

func (r kubescapeReplayRecord) replayAssets() (kubescapeReplayAssets, error) {
	req := r.Request
	return prepareKubescapeArchiveReplay(req.Run, r.Archive, req.Before, req.After,
		"docker.io/velero/velero@sha256:"+r.Runtime.Digest, kubescapeVerifierRepository+req.Verifier.Index, r.Executor)
}

func (r kubescapeReplayRecord) manifest() (object, error) {
	req := r.Request
	digest, err := req.verifiedConfirmation(r.Archive)
	if err != nil || digest != req.Confirmation || !validBenchmarkOwner(req.Run, req.Source) ||
		!retentionDigest.MatchString(r.Runtime.Digest) || len(r.Storage.Disks) < 3 || r.Assets == nil ||
		len(r.Assets) > len(kubescapeReplayRoles) || r.Pending != "" &&
		(len(r.Assets) == len(kubescapeReplayRoles) || kubescapeReplayRoles[len(r.Assets)] != r.Pending) {
		return nil, errKubescapeReplayJournal
	}
	if r.Pending == "" {
		if r.PendingAt != "" {
			return nil, errKubescapeReplayJournal
		}
	} else if pending, err := time.Parse(time.RFC3339, r.PendingAt); err != nil || !pending.Before(r.Archive.Expires) {
		return nil, errKubescapeReplayJournal
	}
	if recovery := r.Recovery; recovery != nil && (!validBenchmarkOwner(recovery.Run, recovery.Source) ||
		recovery.Run == req.Run || !isolationUID.MatchString(recovery.JournalUID) || !validFleetDMAppliedDigest(recovery.PlatformDigest)) {
		return nil, errKubescapeReplayJournal
	}
	assets, err := r.replayAssets()
	if err != nil {
		return nil, errKubescapeReplayJournal
	}
	expected := kubescapeReplayAssetList(assets, r.asset("policy").UID)
	seen := map[string]bool{}
	for i, id := range r.Assets {
		manifest := expected[i].manifest
		if !stageResourceMatches(id, text(manifest, "metadata", "name"), text(manifest, "metadata", "namespace")) || seen[id.UID] {
			return nil, errKubescapeReplayJournal
		}
		seen[id.UID] = true
	}
	if r.Failure == nil && !r.validResult(seen) || r.Failure != nil && !r.validFailure(seen) {
		return nil, errKubescapeReplayJournal
	}
	switch r.Retirement {
	case "":
	case kubescapeRetireVerifier, kubescapeReleaseScratch, kubescapeReclaimScratch, kubescapeScratchRetired,
		kubescapeRetireControls, kubescapeRetireFence, kubescapeReplayRetired:
		if r.Result == nil && r.Failure == nil {
			return nil, errKubescapeReplayJournal
		}
	default:
		return nil, errKubescapeReplayJournal
	}
	payload, err := json.Marshal(r)
	if err != nil || len(payload) > 48<<10 {
		return nil, errKubescapeReplayJournal
	}
	return object{"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": object{
			"name": kubescapeReplayJournalPrefix + req.Run, "namespace": kubescapeReplayJournalNamespace,
			"labels":      object{kubescapeReplayOwner: req.Run, "velero.io/exclude-from-backup": "true"},
			"annotations": object{kubescapeReplayOwner: req.Run + ":" + req.Source},
		},
		"data": object{"record": string(payload)},
	}, nil
}

func openKubescapeReplayJournal(ctx context.Context, c client, record kubescapeReplayRecord) (kubescapeReplayJournal, error) {
	var zero kubescapeReplayJournal
	if c.context != "admin@prod" || record.Pending != "" || record.PendingAt != "" || len(record.Assets) != 0 || record.Recovery != nil ||
		record.Attachment != nil || record.Result != nil || record.Failure != nil {
		return zero, errKubescapeReplayJournal
	}
	manifest, err := record.manifest()
	if err != nil {
		return zero, err
	}
	name := text(manifest, "metadata", "name")
	prior, err := c.get(ctx, "configmap", kubescapeReplayJournalNamespace, name, true)
	if err != nil || prior != nil {
		return zero, errors.Join(err, errKubescapeReplayJournal)
	}
	created, err := c.create(ctx, record.Request.Source, manifest)
	if err != nil {
		return zero, err
	}
	journal := kubescapeReplayJournal{ID: benchmarkIdentity(created), Record: record}
	_, err = journal.readback(ctx, c)
	return journal, err
}

func (j kubescapeReplayJournal) readback(ctx context.Context, c client) (object, error) {
	expected, err := j.Record.manifest()
	if err != nil || !stageResourceMatches(j.ID, text(expected, "metadata", "name"), kubescapeReplayJournalNamespace) {
		return nil, errKubescapeReplayJournal
	}
	current, err := c.get(ctx, "configmap", j.ID.Namespace, j.ID.Name, false)
	if err != nil || !matchesKubescapeReplayJournal(current, expected, j.ID, j.Record.Request.Run) {
		return nil, errors.Join(err, errKubescapeReplayJournal)
	}
	return current, nil
}

func matchesKubescapeReplayJournal(current, expected object, id benchmarkResource, run string) bool {
	if !recoveredNativeObject(current, "v1", "ConfigMap", kubescapeReplayJournalNamespace) || benchmarkIdentity(current) != id ||
		id.Name != text(expected, "metadata", "name") ||
		value(current, "metadata", "ownerReferences") != nil || value(current, "binaryData") != nil ||
		text(current, "metadata", "annotations", kubescapeReplayOwner) != text(expected, "metadata", "annotations", kubescapeReplayOwner) ||
		text(current, "metadata", "labels", kubescapeReplayOwner) != run ||
		text(current, "metadata", "labels", "velero.io/exclude-from-backup") != "true" || len(valueObject(current, "data")) != 1 ||
		text(current, "data", "record") != text(expected, "data", "record") {
		return false
	}
	return true
}

func isRetiredKubescapeReplayJournal(current object) bool {
	j, err := decodeKubescapeReplayJournal(current)
	return err == nil && j.Record.Retirement == kubescapeReplayRetired
}

func decodeKubescapeReplayJournal(current object) (kubescapeReplayJournal, error) {
	var zero kubescapeReplayJournal
	payload := []byte(text(current, "data", "record"))
	var record kubescapeReplayRecord
	if len(payload) > 48<<10 || strictjson.Validate(payload, nil) != nil ||
		json.Unmarshal(payload, &record) != nil {
		return zero, errKubescapeReplayJournal
	}
	expected, err := record.manifest()
	id := benchmarkIdentity(current)
	if err != nil || !matchesKubescapeReplayJournal(current, expected, id, record.Request.Run) ||
		record.Recovery != nil && record.Recovery.JournalUID != id.UID {
		return zero, errKubescapeReplayJournal
	}
	return kubescapeReplayJournal{ID: id, Record: record}, nil
}

func (j *kubescapeReplayJournal) advance(ctx context.Context, c client, role string, id benchmarkResource) error {
	current := j.Record
	if len(current.Assets) >= len(kubescapeReplayRoles) || kubescapeReplayRoles[len(current.Assets)] != role {
		return errKubescapeReplayJournal
	}
	next := current
	switch {
	case current.Pending == "" && id == (benchmarkResource{}):
		next.Pending = role
		next.PendingAt = time.Now().UTC().Format(time.RFC3339)
	case current.Pending == role && id != (benchmarkResource{}) && id.UID != j.ID.UID:
		next.Pending, next.PendingAt = "", ""
		next.Assets = append(slices.Clone(current.Assets), id)
	default:
		return errKubescapeReplayJournal
	}
	return j.replace(ctx, c, next)
}

func (j *kubescapeReplayJournal) replace(ctx context.Context, c client, next kubescapeReplayRecord) error {
	exec, err := j.execution()
	if err != nil || !recoveryJSONEqual(j.Record.Recovery, next.Recovery) {
		return errKubescapeReplayJournal
	}
	return j.writeRecord(ctx, c, exec.Source, next)
}

func (j *kubescapeReplayJournal) writeRecord(ctx context.Context, c client, source string, next kubescapeReplayRecord) error {
	current := j.Record
	if !recoveryJSONEqual(next.Request, current.Request) || next.Archive != current.Archive ||
		next.Runtime != current.Runtime || !recoveryJSONEqual(next.Storage, current.Storage) || next.Executor != current.Executor ||
		current.Failure != nil && !recoveryJSONEqual(next.Failure, current.Failure) {
		return errKubescapeReplayJournal
	}
	body, err := next.manifest()
	if err != nil {
		return err
	}
	cm, err := j.readback(ctx, c)
	if err != nil {
		return err
	}
	if err := sourceCurrent(ctx, c.run, source); err != nil {
		return err
	}
	patchErr := c.patch(ctx, "configmap", j.ID.Namespace, cm,
		object{"op": "test", "path": "/data/record", "value": text(cm, "data", "record")},
		object{"op": "replace", "path": "/data/record", "value": text(body, "data", "record")})
	candidate := kubescapeReplayJournal{ID: j.ID, Record: next, recoverer: j.recoverer}
	if _, err := candidate.readback(ctx, c); err != nil {
		return errors.Join(err, patchErr)
	}
	*j = candidate
	return nil
}

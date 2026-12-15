package main

import (
	"context"
	"encoding/json"
	"errors"
	"slices"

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
	Assets     []benchmarkResource
	Attachment *kubescapeReplayAttachment `json:",omitempty"`
	Result     *benchmarkResource         `json:",omitempty"`
	Retirement string                     `json:",omitempty"`
}

type kubescapeReplayJournal struct {
	ID     benchmarkResource
	Record kubescapeReplayRecord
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
	if !r.validResult(seen) {
		return nil, errKubescapeReplayJournal
	}
	switch r.Retirement {
	case "":
	case kubescapeRetireVerifier, kubescapeReleaseScratch, kubescapeReclaimScratch, kubescapeScratchRetired,
		kubescapeRetireControls, kubescapeRetireFence, kubescapeReplayRetired:
		if r.Result == nil {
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
	if c.context != "admin@prod" || record.Pending != "" || len(record.Assets) != 0 ||
		record.Attachment != nil || record.Result != nil {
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
	payload := []byte(text(current, "data", "record"))
	var record kubescapeReplayRecord
	if len(payload) > 48<<10 || strictjson.Validate(payload, nil) != nil ||
		json.Unmarshal(payload, &record) != nil || record.Retirement != kubescapeReplayRetired {
		return false
	}
	expected, err := record.manifest()
	return err == nil && matchesKubescapeReplayJournal(current, expected, benchmarkIdentity(current), record.Request.Run)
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
	case current.Pending == role && id != (benchmarkResource{}) && id.UID != j.ID.UID:
		next.Pending = ""
		next.Assets = append(slices.Clone(current.Assets), id)
	default:
		return errKubescapeReplayJournal
	}
	return j.replace(ctx, c, next)
}

func (j *kubescapeReplayJournal) replace(ctx context.Context, c client, next kubescapeReplayRecord) error {
	body, err := next.manifest()
	if err != nil {
		return err
	}
	cm, err := j.readback(ctx, c)
	if err != nil {
		return err
	}
	if err := sourceCurrent(ctx, c.run, j.Record.Request.Source); err != nil {
		return err
	}
	patchErr := c.patch(ctx, "configmap", j.ID.Namespace, cm,
		object{"op": "test", "path": "/data/record", "value": text(cm, "data", "record")},
		object{"op": "replace", "path": "/data/record", "value": text(body, "data", "record")})
	candidate := kubescapeReplayJournal{ID: j.ID, Record: next}
	if _, err := candidate.readback(ctx, c); err != nil {
		return errors.Join(err, patchErr)
	}
	*j = candidate
	return nil
}

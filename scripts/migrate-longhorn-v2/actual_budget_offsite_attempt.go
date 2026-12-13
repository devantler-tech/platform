package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"

	"github.com/devantler-tech/platform/internal/strictjson"
)

const actualBudgetOffsiteAttemptPrefix = "actual-budget-offsite-attempt-"

type actualBudgetOffsiteAsset struct {
	role, resource string
	desired        object
}

type actualBudgetOffsiteAttempt struct {
	Run, Source, Confirmation, Executor, HelperDigest string
	Observation                                       actualBudgetOffsiteObservation
	Pending                                           string
	Assets                                            []benchmarkResource
	Proof                                             *actualBudgetOffsiteData       `json:",omitempty"`
	Recovery                                          *actualBudgetOffsiteRetirement `json:",omitempty"`
	Retired                                           bool                           `json:",omitempty"`
}

type actualBudgetOffsiteJournal struct {
	ID      benchmarkResource
	Attempt actualBudgetOffsiteAttempt
}

func (a actualBudgetOffsiteAttempt) asset(role string) benchmarkResource {
	for i, name := range [...]string{"policy", "binding", "namespace", "network", "claim", "modifiers", "restore"} {
		if name == role && i < len(a.Assets) {
			return a.Assets[i]
		}
	}
	return benchmarkResource{}
}

func (a actualBudgetOffsiteAttempt) expectedAssets() ([]actualBudgetOffsiteAsset, error) {
	helper := "docker.io/velero/velero@sha256:" + a.HelperDigest
	policy, err := actualBudgetOffsiteReplayFence(a.Run, a.Observation.Archived, a.Observation.Backup, helper, a.Executor)
	if err != nil {
		return nil, err
	}
	assets, err := actualBudgetOffsiteReplayAssets(a.Run, a.Observation.Archived, a.Observation.Backup, helper)
	if err != nil {
		return nil, err
	}
	binding := benchmarkDenyBinding(text(policy, "metadata", "name"), a.asset("policy").UID)
	valueObject(binding, "metadata")["labels"] = object{actualBudgetReplayOwner: a.Run}
	return []actualBudgetOffsiteAsset{
		{"policy", keeperPolicyKind, policy},
		{"binding", keeperBindingKind, binding},
		{"namespace", "namespace", assets.namespace},
		{"network", "ciliumnetworkpolicy.cilium.io", assets.network},
		{"claim", "persistentvolumeclaim", assets.claim},
		{"modifiers", "configmap", assets.modifiers},
		{"restore", "restore.velero.io", assets.restore},
	}, nil
}

func (a actualBudgetOffsiteAttempt) payload() (string, error) {
	digest, err := keeperTemplateSHA(a.Observation)
	if err != nil || digest != a.Confirmation || !validBenchmarkOwner(a.Run, a.Source) {
		return "", errors.Join(err, errActualBudgetOffsiteSource)
	}
	expected, err := a.expectedAssets()
	if err != nil || len(a.Assets) > len(expected) {
		return "", errors.Join(err, errActualBudgetOffsiteSource)
	}
	if a.Pending != "" && (len(a.Assets) >= len(expected) || expected[len(a.Assets)].role != a.Pending) {
		return "", errActualBudgetOffsiteSource
	}
	seen := map[string]bool{}
	for i, id := range a.Assets {
		want := expected[i].desired
		if !stageResourceMatches(id, text(want, "metadata", "name"), text(want, "metadata", "namespace")) || seen[id.UID] {
			return "", errActualBudgetOffsiteSource
		}
		seen[id.UID] = true
	}
	if a.Retired && a.Proof == nil || a.Proof != nil && (a.Pending != "" || len(a.Assets) != len(expected) || !a.proofValid()) {
		return "", errActualBudgetOffsiteSource
	}
	if a.Recovery != nil && !a.Recovery.valid(a) {
		return "", errActualBudgetOffsiteSource
	}
	encoded, err := json.Marshal(a)
	return string(encoded), err
}

func (a actualBudgetOffsiteAttempt) proofValid() bool {
	proof, original := *a.Proof, a.Observation
	namespace := actualBudgetReplayNamespacePrefix + a.Run
	return proof.Target.Claim == a.asset("claim") && proof.Target.Restore == a.asset("restore") &&
		stageResourceMatches(proof.Target.Pod, original.Archived.Pod.Name, namespace) && proof.Target.Pod.UID != original.Archived.Pod.UID &&
		stageResourceMatches(proof.PV, "pvc-"+proof.Target.Claim.UID, "") && stageResourceMatches(proof.Volume, proof.PV.Name, "longhorn-system") &&
		stageResourceMatches(proof.Transfer, proof.Transfer.Name, "velero") && stageResourceMatches(proof.Attachment, proof.Attachment.Name, "") &&
		proof.Target.Claim.UID != original.Claim.UID && proof.PV.UID != original.PV.UID && proof.Volume.UID != original.Volume.UID &&
		postgresContainerID.MatchString(proof.Process)
}

func openActualBudgetOffsiteAttempt(ctx context.Context, c client, run, source, confirmation string,
	plan actualBudgetOffsiteReplayPlan,
) (actualBudgetOffsiteJournal, error) {
	var zero actualBudgetOffsiteJournal
	selected, err := authorizeActualBudgetOffsiteReplay(os.Getenv)
	if err != nil || c.context != "admin@prod" || run != os.Getenv("GITHUB_RUN_ID") ||
		source != os.Getenv("GITHUB_SHA") || confirmation != selected {
		return zero, errors.Join(err, errActualBudgetOffsiteSource)
	}
	a := actualBudgetOffsiteAttempt{Run: run, Source: source, Confirmation: confirmation, Executor: plan.Executor,
		HelperDigest: plan.Runtime.Digest, Observation: plan.Source, Assets: []benchmarkResource{}}
	payload, err := a.payload()
	if err != nil {
		return zero, err
	}
	name := actualBudgetOffsiteAttemptPrefix + run
	prior, err := c.get(ctx, "configmap", "longhorn-system", name, true)
	if err != nil || prior != nil {
		return zero, errors.Join(err, errActualBudgetOffsiteSource)
	}
	created, err := c.create(ctx, source, object{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": object{"name": name, "namespace": "longhorn-system",
			"labels":      object{"velero.io/exclude-from-backup": "true"},
			"annotations": object{actualBudgetReplayOwner: run + ":" + source}},
		"data": object{"record": payload},
	})
	if err != nil {
		return zero, err
	}
	journal := actualBudgetOffsiteJournal{ID: benchmarkIdentity(created), Attempt: a}
	if _, err := journal.readback(ctx, c); err != nil {
		return zero, err
	}
	return journal, nil
}

func (j actualBudgetOffsiteJournal) readback(ctx context.Context, c client) (object, error) {
	if !stageResourceMatches(j.ID, actualBudgetOffsiteAttemptPrefix+j.Attempt.Run, "longhorn-system") {
		return nil, errActualBudgetOffsiteSource
	}
	current, err := c.get(ctx, "configmap", j.ID.Namespace, j.ID.Name, false)
	expected, payloadErr := j.Attempt.payload()
	if err != nil || payloadErr != nil || !actualBudgetOffsiteJournalMatches(current, j.ID, j.Attempt, expected) {
		return nil, errors.Join(err, payloadErr, errActualBudgetOffsiteSource)
	}
	return current, nil
}

func parseActualBudgetOffsiteJournal(current object, run string) (actualBudgetOffsiteJournal, error) {
	var zero actualBudgetOffsiteJournal
	var attempt actualBudgetOffsiteAttempt
	raw := []byte(text(current, "data", "record"))
	if len(raw) > 24<<10 || strictjson.Validate(raw, nil) != nil || json.Unmarshal(raw, &attempt) != nil || attempt.Run != run {
		return zero, errActualBudgetOffsiteSource
	}
	id := benchmarkIdentity(current)
	canonical, err := attempt.payload()
	if err != nil || !actualBudgetOffsiteJournalMatches(current, id, attempt, canonical) {
		return zero, errors.Join(err, errActualBudgetOffsiteSource)
	}
	return actualBudgetOffsiteJournal{ID: id, Attempt: attempt}, nil
}

func actualBudgetOffsiteJournalMatches(current object, id benchmarkResource, attempt actualBudgetOffsiteAttempt, payload string) bool {
	return stageResourceMatches(id, actualBudgetOffsiteAttemptPrefix+attempt.Run, "longhorn-system") &&
		recoveredNativeObject(current, "v1", "ConfigMap", id.Namespace) && benchmarkIdentity(current) == id &&
		text(current, "data", "record") == payload && len(valueObject(current, "data")) == 1 &&
		value(current, "metadata", "ownerReferences") == nil && text(current, "metadata", "labels", "velero.io/exclude-from-backup") == "true" &&
		text(current, "metadata", "annotations", actualBudgetReplayOwner) == attempt.Run+":"+attempt.Source
}

func (j *actualBudgetOffsiteJournal) record(ctx context.Context, c client, next actualBudgetOffsiteAttempt) error {
	return j.replace(ctx, c, j.Attempt.Source, next)
}

func (j *actualBudgetOffsiteJournal) replace(ctx context.Context, c client, source string, next actualBudgetOffsiteAttempt) error {
	if next.Run != j.Attempt.Run || next.Source != j.Attempt.Source || next.Confirmation != j.Attempt.Confirmation ||
		next.Executor != j.Attempt.Executor || next.HelperDigest != j.Attempt.HelperDigest || next.Observation != j.Attempt.Observation ||
		j.Attempt.Retired || j.Attempt.Proof != nil && (next.Proof == nil || *next.Proof != *j.Attempt.Proof) ||
		j.Attempt.Recovery != nil && (!next.Recovery.completes(*j.Attempt.Recovery) || !slices.Equal(next.Assets, j.Attempt.Assets)) {
		return errActualBudgetOffsiteSource
	}
	payload, err := next.payload()
	if err != nil {
		return err
	}
	current, err := j.readback(ctx, c)
	if err != nil || sourceCurrent(ctx, c.run, source) != nil {
		return errors.Join(err, errActualBudgetOffsiteSource)
	}
	writeErr := c.patch(ctx, "configmap", j.ID.Namespace, current,
		object{"op": "test", "path": "/data/record", "value": text(current, "data", "record")},
		object{"op": "replace", "path": "/data/record", "value": payload})
	candidate := actualBudgetOffsiteJournal{ID: j.ID, Attempt: next}
	if _, err := candidate.readback(ctx, c); err != nil {
		return errors.Join(err, writeErr, errActualBudgetOffsiteSource)
	}
	*j = candidate
	return nil
}

func (j *actualBudgetOffsiteJournal) createAsset(ctx context.Context, c client, role string) error {
	expected, err := j.Attempt.expectedAssets()
	index := len(j.Attempt.Assets)
	if err != nil || j.Attempt.Proof != nil || j.Attempt.Pending != "" || index >= len(expected) || expected[index].role != role {
		return errors.Join(err, errActualBudgetOffsiteSource)
	}
	asset := expected[index]
	name, namespace := text(asset.desired, "metadata", "name"), text(asset.desired, "metadata", "namespace")
	prior, err := c.get(ctx, asset.resource, namespace, name, true)
	if err != nil || prior != nil {
		return errors.Join(err, errActualBudgetOffsiteSource)
	}
	next := j.Attempt
	next.Pending = role
	if err := j.record(ctx, c, next); err != nil {
		return err
	}
	created, err := c.create(ctx, j.Attempt.Source, asset.desired)
	if err != nil {
		return err
	}
	id := benchmarkIdentity(created)
	current, err := c.get(ctx, asset.resource, namespace, name, false)
	if err != nil || id.UID == j.ID.UID || !actualBudgetOffsiteAssetMatches(current, asset.desired, id, j.Attempt.Run) {
		return errors.Join(err, errActualBudgetOffsiteSource)
	}
	next = j.Attempt
	next.Pending = ""
	next.Assets = append(slices.Clone(next.Assets), id)
	return j.record(ctx, c, next)
}

func actualBudgetOffsiteAssetMatches(current, desired object, id benchmarkResource, run string) bool {
	if text(desired, "kind") == "Restore" {
		return filesystemReplayRestoreMatches(current, desired, id, actualBudgetReplayOwner, run)
	}
	return openBaoAuditReplayAssetMatches(current, desired, id)
}

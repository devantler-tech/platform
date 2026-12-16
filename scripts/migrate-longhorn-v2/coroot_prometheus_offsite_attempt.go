package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"
)

const corootPrometheusReplayAttemptPrefix = "prometheus-replay-attempt-"

type corootPrometheusReplayAsset struct {
	role, resource string
	desired        object
}

type corootPrometheusReplayAttempt struct {
	Run, Source, Confirmation, Executor, HelperDigest string
	Observation                                       corootPrometheusReplayObservation
	Pending                                           string
	Assets                                            []benchmarkResource
	Retirement                                        *corootPrometheusReplayRetirement `json:",omitempty"`
}

func (a corootPrometheusReplayAttempt) expectedAssets() ([]corootPrometheusReplayAsset, error) {
	helper := "docker.io/velero/velero@sha256:" + a.HelperDigest
	policy, err := corootPrometheusReplayFence(a.Run, a.Observation.Archive, helper, a.Executor)
	if err != nil {
		return nil, err
	}
	manifests, err := corootPrometheusOffsiteAssets(a.Run, a.Observation.Archive, helper)
	if err != nil {
		return nil, err
	}
	namespace := text(policy, "metadata", "name")
	binding := benchmarkDenyBinding(namespace, a.asset("policy").UID)
	valueObject(binding, "metadata")["labels"] = object{corootPrometheusReplayOwner: a.Run}
	return []corootPrometheusReplayAsset{
		{"policy", keeperPolicyKind, policy},
		{"binding", keeperBindingKind, binding},
		{"namespace", "namespace", manifests.namespace},
		{"network", "ciliumnetworkpolicy.cilium.io", manifests.network},
		{"claim", "persistentvolumeclaim", manifests.claim},
		{"modifiers", "configmap", manifests.modifiers},
		{"restore", "restore.velero.io", manifests.restore},
	}, nil
}

var corootPrometheusReplayRoles = [...]string{"policy", "binding", "namespace", "network", "claim", "modifiers", "restore"}

func (a corootPrometheusReplayAttempt) asset(role string) benchmarkResource {
	i := slices.Index(corootPrometheusReplayRoles[:], role)
	if i < 0 || i >= len(a.Assets) {
		return benchmarkResource{}
	}
	return a.Assets[i]
}

func (a corootPrometheusReplayAttempt) payload() (string, error) {
	expect, err := a.expectedAssets()
	digest, digestErr := keeperTemplateSHA(a.Observation)
	if err != nil || digestErr != nil || !validBenchmarkOwner(a.Run, a.Source) ||
		!retentionDigest.MatchString(a.Confirmation) || digest != a.Confirmation ||
		a.Assets == nil || len(a.Assets) > len(expect) || a.Pending != "" &&
		(len(a.Assets) >= len(expect) || a.Pending != expect[len(a.Assets)].role) {
		return "", errors.Join(err, digestErr, errCorootPrometheusOffsiteArchive)
	}
	if a.Retirement != nil && (a.Pending != "" || !a.Retirement.valid(a)) {
		return "", errCorootPrometheusOffsiteArchive
	}
	seen := map[string]bool{}
	for i, id := range a.Assets {
		want := expect[i].desired
		if !stageResourceMatches(id, text(want, "metadata", "name"), text(want, "metadata", "namespace")) || seen[id.UID] {
			return "", errCorootPrometheusOffsiteArchive
		}
		seen[id.UID] = true
	}
	encoded, err := json.Marshal(a)
	return string(encoded), err
}

type corootPrometheusReplayJournalState struct {
	ID      benchmarkResource
	Attempt corootPrometheusReplayAttempt
}

func openCorootPrometheusReplayAttempt(ctx context.Context, c client, run, source, confirmation string,
	plan corootPrometheusReplayPlan,
) (corootPrometheusReplayJournalState, error) {
	var zero corootPrometheusReplayJournalState
	selected, err := authorizeCorootPrometheusReplay(os.Getenv)
	if err != nil || c.context != "admin@prod" || run != os.Getenv("GITHUB_RUN_ID") ||
		source != os.Getenv("GITHUB_SHA") || confirmation != selected {
		return zero, errors.Join(err, errCorootPrometheusOffsiteArchive)
	}
	a := corootPrometheusReplayAttempt{Run: run, Source: source, Confirmation: confirmation, Executor: plan.Executor,
		HelperDigest: plan.Runtime.Digest, Observation: plan.Source, Assets: []benchmarkResource{}}
	payload, err := a.payload()
	if err != nil {
		return zero, err
	}
	name := corootPrometheusReplayAttemptPrefix + run
	prior, err := c.get(ctx, "configmap", "longhorn-system", name, true)
	if err != nil || prior != nil {
		return zero, errors.Join(err, errCorootPrometheusOffsiteArchive)
	}
	body := object{"apiVersion": "v1", "kind": "ConfigMap", "metadata": object{
		"name": name, "namespace": "longhorn-system", "labels": object{"velero.io/exclude-from-backup": "true"},
		"annotations": object{corootPrometheusReplayOwner: run + ":" + source},
	}, "data": object{"record": payload}}
	created, err := c.create(ctx, source, body)
	if err != nil {
		return zero, err
	}
	j := corootPrometheusReplayJournalState{ID: benchmarkIdentity(created), Attempt: a}
	if _, err := j.readback(ctx, c); err != nil {
		return zero, err
	}
	return j, nil
}

func (j corootPrometheusReplayJournalState) readback(ctx context.Context, c client) (object, error) {
	if !stageResourceMatches(j.ID, corootPrometheusReplayAttemptPrefix+j.Attempt.Run, "longhorn-system") {
		return nil, errCorootPrometheusOffsiteArchive
	}
	cm, err := c.get(ctx, "configmap", j.ID.Namespace, j.ID.Name, false)
	raw, payloadErr := j.Attempt.payload()
	if err != nil || payloadErr != nil || !recoveredNativeObject(cm, "v1", "ConfigMap", j.ID.Namespace) ||
		benchmarkIdentity(cm) != j.ID || text(cm, "data", "record") != raw || len(valueObject(cm, "data")) != 1 ||
		value(cm, "metadata", "ownerReferences") != nil ||
		text(cm, "metadata", "annotations", corootPrometheusReplayOwner) != j.Attempt.Run+":"+j.Attempt.Source {
		return nil, errors.Join(err, payloadErr, errCorootPrometheusOffsiteArchive)
	}
	return cm, nil
}

func (j *corootPrometheusReplayJournalState) advance(ctx context.Context, c client, role string, id benchmarkResource) error {
	before := j.Attempt
	if before.Retirement != nil {
		return errCorootPrometheusOffsiteArchive
	}
	next := before
	if before.Pending == "" && id == (benchmarkResource{}) {
		next.Pending = role
	} else if before.Pending == role && id != (benchmarkResource{}) && id.UID != j.ID.UID {
		next.Pending = ""
		next.Assets = append(slices.Clone(before.Assets), id)
	} else {
		return errCorootPrometheusOffsiteArchive
	}
	return j.replace(ctx, c, before.Source, next)
}

func (j *corootPrometheusReplayJournalState) replace(ctx context.Context, c client, currentSource string, next corootPrometheusReplayAttempt) error {
	payload, err := next.payload()
	if err != nil {
		return err
	}
	cm, err := j.readback(ctx, c)
	if err != nil || sourceCurrent(ctx, c.run, currentSource) != nil {
		return errors.Join(err, errCorootPrometheusOffsiteArchive)
	}
	writeErr := c.patch(ctx, "configmap", j.ID.Namespace, cm,
		object{"op": "test", "path": "/data/record", "value": text(cm, "data", "record")},
		object{"op": "replace", "path": "/data/record", "value": payload})
	candidate := corootPrometheusReplayJournalState{ID: j.ID, Attempt: next}
	if _, err := candidate.readback(ctx, c); err != nil {
		return errors.Join(err, writeErr, errCorootPrometheusOffsiteArchive)
	}
	*j = candidate
	return nil
}

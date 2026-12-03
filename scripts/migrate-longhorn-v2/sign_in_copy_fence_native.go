package main

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/devantler-tech/platform/internal/strictjson"
)

func (j *signInCopyJournal) installCopyFence(ctx context.Context, executor string) (object, error) {
	record := j.record
	desired := signInCopyFence(record.Run, record.Source, executor)
	owner := record.Run + ":" + record.Source
	if err := j.advance(ctx, "policy-create-requested", nil); err != nil {
		return nil, err
	}
	policy, err := j.c.create(ctx, record.Source, desired)
	policyID := benchmarkIdentity(policy)
	if err != nil || !matchesOwnedBenchmarkPolicy(policy, desired, policyID.UID) ||
		text(policy, "metadata", "annotations", signInCopyOwner) != owner {
		return nil, errors.Join(err, errSignInCopyJournal)
	}
	if err := j.advance(ctx, "binding-create-requested", func(r *signInCopyRecord) {
		r.Policy = policyID
	}); err != nil {
		return nil, err
	}
	name := text(desired, "metadata", "name")
	bindingSpec := benchmarkDenyBinding(name, policyID.UID)
	valueObject(bindingSpec, "metadata")["annotations"] = object{signInCopyOwner: owner}
	binding, err := j.c.create(ctx, record.Source, bindingSpec)
	bindingID := benchmarkIdentity(binding)
	receipt := benchmarkFenceReceipt{PolicyUID: policyID.UID, BindingUID: bindingID.UID}
	if err != nil || !matchesOwnedBenchmarkFence(policy, binding, desired, receipt) ||
		text(binding, "metadata", "annotations", signInCopyOwner) != owner {
		return nil, errors.Join(err, errSignInCopyJournal)
	}
	if err := j.advance(ctx, "fence-installed", func(r *signInCopyRecord) {
		r.Binding = bindingID
	}); err != nil {
		return nil, err
	}
	return desired, nil
}

func (j *signInCopyJournal) proveCopyFence(ctx context.Context, policy, authorizedPod object, before []benchmarkAPIServer) (benchmarkAdmissionEpoch, error) {
	var epoch benchmarkAdmissionEpoch
	var lastProof error
	receipt := benchmarkFenceReceipt{PolicyUID: j.record.Policy.UID, BindingUID: j.record.Binding.UID}
	err := waitReadyWithin(ctx, 75*time.Second, func(ctx context.Context) error {
		epoch, lastProof = proveReferenceFenceForRoster(ctx, j.c, j.record.Source, "", policy, receipt, before,
			func(ctx context.Context, direct *http.Client, endpoint *url.URL) error {
				return probeSignInCopyFence(ctx, direct, endpoint, policy, authorizedPod)
			})
		return lastProof
	})
	return epoch, errors.Join(err, lastProof)
}

func probeSignInCopyFence(ctx context.Context, c *http.Client, endpoint *url.URL, policy, authorizedPod object) error {
	const resource = "/api/v1/namespaces/" + signInCopyNamespace + "/pods"
	const probeName = "codex-sign-in-admission-probe"
	policyName := text(policy, "metadata", "name")
	for _, claim := range []string{signInCopyOriginal, signInCopyTarget} {
		probe := keeperPodProbe(claim)
		meta := valueObject(probe, "metadata")
		meta["namespace"], meta["name"] = signInCopyNamespace, probeName
		status, raw, err := benchmarkAdmissionRequest(ctx, c, endpoint, resource, http.MethodPost, "application/json", probe)
		if err != nil || !benchmarkDenialMatches(status, raw, "", "pods", probeName, policyName, policyName, signInCopyFenceDenied) {
			return errors.New("the serving API did not prove the Codex sign-in mount fence")
		}
	}
	if authorizedPod != nil {
		status, raw, err := benchmarkAdmissionRequest(ctx, c, endpoint, resource, http.MethodPost, "application/json", authorizedPod)
		var admitted object
		if err != nil || status != http.StatusCreated || strictjson.Validate(raw, nil) != nil ||
			json.Unmarshal(raw, &admitted) != nil ||
			!matchStorageCopyVolumePodShape(admitted, authorizedPod, signInCopyNamespace, signInCopyOwner) {
			return errors.New("the serving API did not admit the exact Codex sign-in copy pod in dry-run")
		}
	}
	return nil
}

func signInSourceHoldFence(policy object) object {
	updated := maps.Clone(policy)
	spec := maps.Clone(valueObject(policy, "spec"))
	expression := "!(has(object.spec.volumes) && object.spec.volumes.exists(v, has(v.persistentVolumeClaim) && " +
		"v.persistentVolumeClaim.claimName == " + strconv.Quote(signInCopyOriginal) + "))"
	spec["validations"] = []any{object{"message": signInCopyFenceDenied, "expression": expression, "reason": "Forbidden"}}
	updated["spec"] = spec
	return updated
}

func (j *signInCopyJournal) releaseCopiedDestination(ctx context.Context, fence object, roster []benchmarkAPIServer) error {
	if j.record.Phase != "copy-verified" || j.record.PV.UID == "" || j.record.Volume.UID == "" {
		return errSignInCopyJournal
	}
	if err := j.proveDetachedCopy(ctx); err != nil {
		return err
	}
	if err := j.advance(ctx, "original-only-fence-requested", nil); err != nil {
		return err
	}
	r := j.record
	policy, err := j.c.get(ctx, keeperPolicyKind, "", r.Policy.Name, false)
	if err != nil {
		return err
	}
	binding, err := j.c.get(ctx, keeperBindingKind, "", r.Binding.Name, false)
	if err != nil {
		return err
	}
	receipt := benchmarkFenceReceipt{PolicyUID: r.Policy.UID, BindingUID: r.Binding.UID}
	if !matchesOwnedBenchmarkFence(policy, binding, fence, receipt) ||
		text(policy, "metadata", "annotations", signInCopyOwner) != r.Run+":"+r.Source ||
		text(binding, "metadata", "annotations", signInCopyOwner) != r.Run+":"+r.Source {
		return errSignInCopyJournal
	}
	updated := signInSourceHoldFence(fence)
	if err := sourceCurrent(ctx, j.c.run, r.Source); err != nil {
		return err
	}
	writeErr := j.c.patch(ctx, keeperPolicyKind, "", policy,
		object{"op": "test", "path": "/spec/validations", "value": value(fence, "spec", "validations")},
		object{"op": "replace", "path": "/spec/validations", "value": value(updated, "spec", "validations")})
	err = waitReadyWithin(ctx, 75*time.Second, func(ctx context.Context) error {
		_, err := proveReferenceFenceForRoster(ctx, j.c, r.Source, "", updated, receipt, roster,
			func(ctx context.Context, c *http.Client, endpoint *url.URL) error {
				return probeSignInSourceHold(ctx, c, endpoint, updated)
			})
		return err
	})
	if err != nil {
		return errors.Join(writeErr, err)
	}
	return nil
}

func probeSignInSourceHold(ctx context.Context, c *http.Client, endpoint *url.URL, policy object) error {
	const resource = "/api/v1/namespaces/" + signInCopyNamespace + "/pods"
	const probeName = "codex-sign-in-admission-probe"
	name := text(policy, "metadata", "name")
	original := keeperPodProbe(signInCopyOriginal)
	valueObject(original, "metadata")["namespace"] = signInCopyNamespace
	valueObject(original, "metadata")["name"] = probeName
	status, raw, err := benchmarkAdmissionRequest(ctx, c, endpoint, resource, http.MethodPost, "application/json", original)
	if err != nil || !benchmarkDenialMatches(status, raw, "", "pods", probeName, name, name, signInCopyFenceDenied) {
		return errors.New("the serving API did not confirm the retained source remains fenced")
	}
	target := keeperPodProbe(signInCopyTarget)
	valueObject(target, "metadata")["namespace"] = signInCopyNamespace
	valueObject(target, "metadata")["name"] = probeName
	status, raw, err = benchmarkAdmissionRequest(ctx, c, endpoint, resource, http.MethodPost, "application/json", target)
	var accepted object
	if err != nil || status != http.StatusCreated || strictjson.Validate(raw, nil) != nil ||
		json.Unmarshal(raw, &accepted) != nil || text(accepted, "kind") != "Pod" ||
		text(accepted, "metadata", "name") != probeName || text(accepted, "metadata", "namespace") != signInCopyNamespace ||
		!mountsSignInCopyClaim(valueObject(accepted, "spec"), signInCopyTarget) ||
		mountsSignInCopyClaim(valueObject(accepted, "spec"), signInCopyOriginal) {
		return errors.New("the serving API did not admit the copied destination in dry-run")
	}
	return nil
}

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/devantler-tech/platform/internal/strictjson"
)

func (j *signInCopyJournal) installCopyFence(ctx context.Context, executor string) (object, error) {
	record := j.record
	if !signInCopyBeforeTarget(record) && record.Phase != "target-reused" {
		return nil, errSignInCopyJournal
	}
	desired := signInCopyFence(record.Run, record.Source, executor)
	owner := record.Run + ":" + record.Source
	name := text(desired, "metadata", "name")
	if record.Phase == "qualified" {
		for _, kind := range []string{keeperPolicyKind, keeperBindingKind} {
			seen, err := j.c.get(ctx, kind, "", name, true)
			if err != nil || seen != nil {
				return nil, errors.Join(err, errSignInCopyJournal)
			}
		}
		if err := j.advance(ctx, "policy-create-requested", nil); err != nil {
			return nil, err
		}
	}
	policy, err := j.readOrCreateFenceObject(ctx, keeperPolicyKind, desired, j.record.Phase == "policy-create-requested")
	policyID := benchmarkIdentity(policy)
	if err != nil || !matchesOwnedBenchmarkPolicy(policy, desired, policyID.UID) ||
		j.record.Policy != (benchmarkResource{}) && j.record.Policy != policyID {
		return nil, errors.Join(err, errSignInCopyJournal)
	}
	if j.record.Phase == "policy-create-requested" {
		if err := j.advance(ctx, "binding-create-requested", func(r *signInCopyRecord) {
			r.Policy = policyID
		}); err != nil {
			return nil, err
		}
	}
	bindingSpec := benchmarkDenyBinding(name, policyID.UID)
	valueObject(bindingSpec, "metadata")["annotations"] = object{signInCopyOwner: owner}
	binding, err := j.readOrCreateFenceObject(ctx, keeperBindingKind, bindingSpec, j.record.Phase == "binding-create-requested")
	bindingID := benchmarkIdentity(binding)
	receipt := benchmarkFenceReceipt{PolicyUID: policyID.UID, BindingUID: bindingID.UID}
	if err != nil || !matchesOwnedBenchmarkFence(policy, binding, desired, receipt) ||
		j.record.Binding != (benchmarkResource{}) && j.record.Binding != bindingID {
		return nil, errors.Join(err, errSignInCopyJournal)
	}
	if j.record.Phase == "binding-create-requested" {
		if err := j.advance(ctx, "fence-installed", func(r *signInCopyRecord) {
			r.Binding = bindingID
		}); err != nil {
			return nil, err
		}
	}
	return desired, nil
}

// A create can commit before its response is delivered. Only a journaled
// create intent permits recovery by exact owner, object or policy binding.
func (j signInCopyJournal) readOrCreateFenceObject(ctx context.Context, kind string, desired object, canCreate bool) (object, error) {
	name := text(desired, "metadata", "name")
	seen, err := j.c.get(ctx, kind, "", name, true)
	if err != nil {
		return nil, err
	}
	var writeErr error
	if seen == nil && canCreate {
		if _, err := j.current(ctx); err != nil {
			return nil, err
		}
		_, writeErr = j.c.create(ctx, j.mutationSource(), desired)
		seen, err = j.c.get(ctx, kind, "", name, false)
	}
	if err != nil || !recoveredNativeObject(seen, text(desired, "apiVersion"), text(desired, "kind"), "") ||
		text(seen, "metadata", "name") != name ||
		text(seen, "metadata", "annotations", signInCopyOwner) != j.record.Run+":"+j.record.Source {
		return nil, errors.Join(err, writeErr, errSignInCopyJournal)
	}
	return seen, nil
}

func (j *signInCopyJournal) proveCopyFence(ctx context.Context, policy, authorizedPod object, before []benchmarkAPIServer) (benchmarkAdmissionEpoch, error) {
	var epoch benchmarkAdmissionEpoch
	var lastProof error
	receipt := benchmarkFenceReceipt{PolicyUID: j.record.Policy.UID, BindingUID: j.record.Binding.UID}
	err := waitReadyWithin(ctx, 75*time.Second, func(ctx context.Context) error {
		epoch, lastProof = proveReferenceFenceForRoster(ctx, j.c, j.mutationSource(), "", policy, receipt, before,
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
		if err != nil {
			return errors.New("the exact Codex sign-in Pod dry-run request failed")
		}
		if status != http.StatusCreated {
			return fmt.Errorf("the serving API refused the exact Codex sign-in Pod dry-run (HTTP %d)", status)
		}
		var admitted object
		if strictjson.Validate(raw, nil) != nil || json.Unmarshal(raw, &admitted) != nil {
			return errors.New("the serving API returned an invalid Codex sign-in Pod dry-run response")
		}
		if field := storageCopyVolumePodShapeMismatch(admitted, authorizedPod, signInCopyNamespace, signInCopyOwner); field != "" {
			return fmt.Errorf("the Codex sign-in Pod dry-run changed %s", field)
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
	if (j.record.Phase != "copy-verified" && j.record.Phase != "original-only-fence-requested") ||
		j.record.PV.UID == "" || j.record.Volume.UID == "" {
		return errSignInCopyJournal
	}
	if err := j.proveDetachedCopy(ctx); err != nil {
		return err
	}
	if j.record.Phase == "copy-verified" {
		if err := j.advance(ctx, "original-only-fence-requested", nil); err != nil {
			return err
		}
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
	updated := signInSourceHoldFence(fence)
	fullFence := matchesOwnedBenchmarkFence(policy, binding, fence, receipt)
	if (!fullFence && !matchesOwnedBenchmarkFence(policy, binding, updated, receipt)) ||
		text(policy, "metadata", "annotations", signInCopyOwner) != r.Run+":"+r.Source ||
		text(binding, "metadata", "annotations", signInCopyOwner) != r.Run+":"+r.Source {
		return errSignInCopyJournal
	}
	var writeErr error
	if fullFence {
		if err := sourceCurrent(ctx, j.c.run, j.mutationSource()); err != nil {
			return err
		}
		writeErr = j.c.patch(ctx, keeperPolicyKind, "", policy,
			object{"op": "test", "path": "/spec/validations", "value": value(fence, "spec", "validations")},
			object{"op": "replace", "path": "/spec/validations", "value": value(updated, "spec", "validations")})
	}
	err = waitReadyWithin(ctx, 75*time.Second, func(ctx context.Context) error {
		_, err := proveReferenceFenceForRoster(ctx, j.c, j.mutationSource(), "", updated, receipt, roster,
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

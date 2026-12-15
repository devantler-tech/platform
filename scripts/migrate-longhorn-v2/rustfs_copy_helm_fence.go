package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

const rustFSHelmGroup = "helm.toolkit.fluxcd.io"
const rustFSHelmProgressMessage = "The RustFS migration owns this HelmRelease and refuses a new reconciliation."

// The pinned Helm controller must persist Reconciling before attempting the
// release action. Allow an already recorded reconcile to finish, but reject a
// new start against the same release, including a stale controller read.
func rustFSHelmProgressFence(r rustFSCopyRecord) object {
	progress := func(root string) string {
		return "has(" + root + ".status) && has(" + root + ".status.conditions) && " +
			root + ".status.conditions.exists(condition, condition.type == 'Reconciling' && condition.status == 'True')"
	}
	match := "request.namespace == " + strconv.Quote(rustFSNamespace) + " && request.name == " + strconv.Quote(rustFSRelease)
	owned := "dyn(oldObject.metadata).uid == " + strconv.Quote(r.Original.Release.UID) +
		" && dyn(object.metadata).uid == " + strconv.Quote(r.Original.Release.UID)
	policy := benchmarkReferencePolicy("lh-rustfs-helm-progress-"+r.Run, rustFSHelmGroup, "v2", "Namespaced",
		[]any{"helmreleases/status"}, match, owned+" && (("+progress("oldObject")+") || !("+progress("object")+"))")
	value(policy, "spec", "matchConstraints", "resourceRules").([]any)[0].(object)["operations"] = []any{"UPDATE"}
	value(policy, "spec", "validations").([]any)[0].(object)["message"] = rustFSHelmProgressMessage
	return policy
}

func probeRustFSHelmProgress(ctx context.Context, peer *http.Client, address *url.URL,
	r rustFSCopyRecord, release, policy object) error {
	version := text(release, "metadata", "resourceVersion")
	generation, known := nativeObservationUint(value(release, "metadata", "generation"))
	conditions, _ := value(release, "status", "conditions").([]any)
	if !rustFSRecordedRelease(release, r) || version == "" || !known || generation == 0 || len(conditions) == 0 ||
		conditionsTrue(valueObject(release, "status"), "Reconciling") {
		return errRustFSCopy
	}
	stable := make([]any, 0, len(conditions)+1)
	for _, raw := range conditions {
		condition, ok := raw.(object)
		if !ok {
			return errRustFSCopy
		}
		if text(condition, "type") != "Reconciling" {
			stable = append(stable, condition)
		}
	}
	path := "/apis/" + rustFSHelmGroup + "/v2/namespaces/" + rustFSNamespace + "/helmreleases/" + rustFSRelease + "/status"
	patch := func(conditions []any) (int, []byte, error) {
		return benchmarkAdmissionRequest(ctx, peer, address, path, http.MethodPatch, "application/json-patch+json", []object{
			{"op": "test", "path": "/metadata/resourceVersion", "value": version},
			{"op": "test", "path": "/metadata/uid", "value": r.Original.Release.UID},
			{"op": "replace", "path": "/status/conditions", "value": conditions},
		})
	}
	attempt := append(stable, object{
		"type": "Reconciling", "status": "True", "reason": "Progressing", "observedGeneration": generation,
		"lastTransitionTime": time.Now().UTC().Format(time.RFC3339), "message": "RustFS migration admission dry-run",
	})
	code, raw, err := patch(attempt)
	name := text(policy, "metadata", "name")
	if err != nil || !benchmarkDenialMatches(code, raw, rustFSHelmGroup, "helmreleases", rustFSRelease,
		name, name, rustFSHelmProgressMessage) {
		return nativeReclaimProbeFailure("RustFS new Helm reconciliation", code)
	}
	code, raw, err = patch(stable)
	var observed object
	if err != nil || code != http.StatusOK || json.Unmarshal(raw, &observed) != nil ||
		benchmarkIdentity(observed) != r.Original.Release || conditionsTrue(valueObject(observed, "status"), "Reconciling") {
		return nativeReclaimProbeFailure("RustFS idle Helm reconciliation", code)
	}
	return nil
}

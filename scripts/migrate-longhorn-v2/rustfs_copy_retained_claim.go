package main

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
)

const rustFSRetainedClaimMessage = "The original RustFS claim is retained for recovery."

func rustFSRetainedClaimProbeName(r rustFSCopyRecord) string {
	return "lh-rustfs-retained-probe-" + r.Run
}

func rustFSRetainedClaimFence(r rustFSCopyRecord) object {
	policy := benchmarkReferencePolicy("lh-rustfs-retained-claim-"+r.Run, "", "v1", "Namespaced", []any{"pods"},
		rustFSStorageConsumerMatch(r.Original.Claim.Name, r.Original.Claim.Name), "false")
	valueObject(policy, "metadata")["annotations"] = object{rustFSCopyOwner: r.Run + ":" + r.Source}
	value(policy, "spec", "validations").([]any)[0].(object)["message"] = rustFSRetainedClaimMessage
	return policy
}

func excludeRustFSRetainedClaimDryRun(policy object, r rustFSCopyRecord) {
	spec := valueObject(policy, "spec")
	conditions := value(spec, "matchConditions").([]any)
	spec["matchConditions"] = append(conditions, object{
		"name": "allows-retained-guard-dry-run",
		"expression": "!(request.operation == 'CREATE' && has(request.dryRun) && request.dryRun && object.metadata.name == " +
			strconv.Quote(rustFSRetainedClaimProbeName(r)) + ")",
	})
}

func (c client) proveRustFSRetainedClaimFence(ctx context.Context, r rustFSCopyRecord, policy object, source string) error {
	return proveReferenceFenceOnServingAPIs(ctx, c, source, r.Stage.AttemptRun, policy, r.RetainedClaimFence,
		func(ctx context.Context, peer *http.Client, address *url.URL) error {
			path := "/api/v1/namespaces/" + rustFSNamespace + "/pods"
			name := text(policy, "metadata", "name")
			probe := rustFSRetainedClaimProbeName(r)
			pod := keeperPodProbe(r.Original.Claim.Name)
			pod["metadata"] = object{"name": probe, "namespace": rustFSNamespace}
			code, raw, err := benchmarkAdmissionRequest(ctx, peer, address, path, http.MethodPost, "application/json", pod)
			if err != nil || !benchmarkDenialMatches(code, raw, "", "pods", probe, name, name, rustFSRetainedClaimMessage) {
				return nativeReclaimProbeFailure("RustFS obsolete original claim", code)
			}
			return nil
		})
}

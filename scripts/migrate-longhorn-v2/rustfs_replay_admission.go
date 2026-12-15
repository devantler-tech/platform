package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"reflect"
	"time"

	"github.com/devantler-tech/platform/internal/strictjson"
)

func proveRustFSReplayAdmission(ctx context.Context, c client, run, source string, plan rustFSReplayPlan, receipt benchmarkFenceReceipt) error {
	namespace := rustFSReplayNamespacePrefix + run
	if !validBenchmarkOwner(run, source) || text(plan.Policy, "metadata", "name") != namespace ||
		!isolationUID.MatchString(receipt.PolicyUID) || !isolationUID.MatchString(receipt.BindingUID) ||
		receipt.PolicyUID == receipt.BindingUID {
		return errRustFSReplayScope
	}
	probe := func(ctx context.Context, api *http.Client, endpoint *url.URL) error {
		path := "/api/v1/namespaces/" + namespace + "/pods"
		approved := rustFSReplayApplication(run)
		code, raw, err := benchmarkAdmissionRequest(ctx, api, endpoint, path, http.MethodPost, "application/json", approved)
		var native object
		if err != nil || code != http.StatusCreated || strictjson.Validate(raw, nil) != nil || json.Unmarshal(raw, &native) != nil ||
			!matchStorageCopyVolumePodShape(native, approved, namespace, rustFSReplayOwner) ||
			!reflect.DeepEqual(value(native, "spec", "nodeSelector"), value(approved, "spec", "nodeSelector")) {
			return errRustFSReplayScope
		}
		foreign := keeperPodProbe(rustFSClaim)
		name := plan.Source.Archive.Pod.Name
		foreign["metadata"] = object{"name": name, "namespace": namespace}
		code, raw, err = benchmarkAdmissionRequest(ctx, api, endpoint, path, http.MethodPost, "application/json", foreign)
		if err != nil || !benchmarkDenialMatches(code, raw, "", "pods", name, namespace, namespace, rustFSReplayDeny) {
			return errRustFSReplayScope
		}
		return nil
	}
	return waitReadyWithin(ctx, 75*time.Second, func(ctx context.Context) error {
		return proveReferenceFenceOnServingAPIs(ctx, c, source, "", plan.Policy, receipt, probe)
	})
}

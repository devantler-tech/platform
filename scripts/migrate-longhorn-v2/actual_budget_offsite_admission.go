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

func proveActualBudgetOffsiteReplayAdmission(ctx context.Context, c client, run, source string, plan actualBudgetOffsiteReplayPlan,
	receipt benchmarkFenceReceipt,
) error {
	namespace := actualBudgetReplayNamespacePrefix + run
	if !validBenchmarkOwner(run, source) || text(plan.Policy, "metadata", "name") != namespace {
		return errActualBudgetOffsiteSource
	}
	probe := func(ctx context.Context, api *http.Client, endpoint *url.URL) error {
		// The production Restore does not yet exist. Use the already verified
		// Backup UID for the dry-run shape. The live Pod must use the new UID.
		placeholder := benchmarkResource{Name: namespace, Namespace: "velero", UID: plan.Source.Backup.Parent.UID}
		helper := "docker.io/velero/velero@sha256:" + plan.Runtime.Digest
		approved := actualBudgetOffsiteReplayPod(run, helper, plan.Source, placeholder)
		path := "/api/v1/namespaces/" + namespace + "/pods"
		code, raw, err := benchmarkAdmissionRequest(ctx, api, endpoint, path, http.MethodPost, "application/json", approved)
		var pod object
		if err != nil || code != http.StatusCreated || strictjson.Validate(raw, nil) != nil || json.Unmarshal(raw, &pod) != nil ||
			!matchStorageCopyVolumePodShape(pod, approved, namespace, actualBudgetReplayOwner) ||
			!reflect.DeepEqual(value(pod, "spec", "nodeSelector"), value(approved, "spec", "nodeSelector")) ||
			text(pod, "spec", "serviceAccountName") != "default" {
			return errActualBudgetOffsiteSource
		}
		verifier := value(approved, "spec", "containers").([]any)[0].(object)
		verifier["volumeMounts"].([]any)[0].(object)["readOnly"] = false
		code, raw, err = benchmarkAdmissionRequest(ctx, api, endpoint, path, http.MethodPost, "application/json", approved)
		if err != nil || !benchmarkDenialMatches(code, raw, "", "pods", plan.Source.Archived.Pod.Name,
			namespace, namespace, actualBudgetOffsiteReplayDenied) {
			return errActualBudgetOffsiteSource
		}
		return nil
	}
	return waitReadyWithin(ctx, 75*time.Second, func(ctx context.Context) error {
		return proveReferenceFenceOnServingAPIs(ctx, c, source, "", plan.Policy, receipt, probe)
	})
}

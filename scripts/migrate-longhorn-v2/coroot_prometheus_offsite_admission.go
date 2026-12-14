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

func proveCorootPrometheusReplayAdmission(ctx context.Context, c client, run, source string, plan corootPrometheusReplayPlan,
	receipt benchmarkFenceReceipt,
) error {
	namespace := corootPrometheusReplayPrefix + run
	if !validBenchmarkOwner(run, source) || text(plan.Policy, "metadata", "name") != namespace {
		return errCorootPrometheusOffsiteArchive
	}
	probe := func(ctx context.Context, api *http.Client, endpoint *url.URL) error {
		// In the dry-run the real Restore is not created yet. A previously read
		// Velero UID supplies the shape. Live verification binds the new UID.
		placeholder := benchmarkResource{Name: namespace, Namespace: "velero", UID: plan.Source.Archive.Backup.Parent.UID}
		helper := "docker.io/velero/velero@sha256:" + plan.Runtime.Digest
		approved := corootPrometheusOffsitePod(run, helper, plan.Source.Archive, placeholder)
		path := "/api/v1/namespaces/" + namespace + "/pods"
		code, raw, err := benchmarkAdmissionRequest(ctx, api, endpoint, path, http.MethodPost, "application/json", approved)
		var pod object
		if err != nil || code != http.StatusCreated || strictjson.Validate(raw, nil) != nil || json.Unmarshal(raw, &pod) != nil ||
			!matchStorageCopyVolumePodShape(pod, approved, namespace, corootPrometheusReplayOwner) ||
			!reflect.DeepEqual(value(pod, "spec", "nodeSelector"), value(approved, "spec", "nodeSelector")) ||
			text(pod, "spec", "serviceAccountName") != "default" {
			return errCorootPrometheusOffsiteArchive
		}
		reader := value(approved, "spec", "containers").([]any)[0].(object)
		reader["args"] = []any{"--config.file=/config/prometheus.yml"}
		code, raw, err = benchmarkAdmissionRequest(ctx, api, endpoint, path, http.MethodPost, "application/json", approved)
		if err != nil || !benchmarkDenialMatches(code, raw, "", "pods", plan.Source.Archive.Pod.Name,
			namespace, namespace, corootPrometheusReplayDenied) {
			return errCorootPrometheusOffsiteArchive
		}
		return nil
	}
	return waitReadyWithin(ctx, 75*time.Second, func(ctx context.Context) error {
		return proveReferenceFenceOnServingAPIs(ctx, c, source, "", plan.Policy, receipt, probe)
	})
}

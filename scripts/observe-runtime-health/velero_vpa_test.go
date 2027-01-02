package main

import (
	"context"
	"strings"
	"testing"
)

func TestVeleroVPAMode(t *testing.T) {
	const (
		deploymentPath = "/apis/apps/v1/namespaces/velero/deployments/velero"
		vpaPath        = "/apis/autoscaling.k8s.io/v1/namespaces/velero/verticalpodautoscalers/velero-deployment"
		deployment     = `{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"namespace":"velero","name":"velero","uid":"current-uid"}}`
		owner          = `{"apiVersion":"apps/v1","kind":"Deployment","name":"velero","uid":"current-uid"}`
		target         = `{"apiVersion":"apps/v1","kind":"Deployment","name":"velero"}`
		policy         = `{"containerName":"*","mode":"Auto","controlledValues":"RequestsOnly"}`
		vpa            = `{"apiVersion":"autoscaling.k8s.io/v1","kind":"VerticalPodAutoscaler",` +
			`"metadata":{"name":"velero-deployment","namespace":"velero","ownerReferences":[` + owner + `]},` +
			`"spec":{"targetRef":` + target + `,"resourcePolicy":{"containerPolicies":[` + policy + `]}}}`
	)
	for _, tc := range []struct {
		name      string
		responses []string
		mode      string
		code      int
	}{
		{"requests only", []string{deployment, vpa}, "REQUESTS_ONLY", 0},
		{"requests and limits", []string{deployment, strings.Replace(vpa, "RequestsOnly", "RequestsAndLimits", 1)}, "REQUESTS_AND_LIMITS", 3},
		{"default container policy mode", []string{deployment, strings.Replace(vpa, `"mode":"Auto",`, "", 1)}, "REQUESTS_ONLY", 0},
		{"unavailable Deployment", []string{""}, "UNKNOWN", 2},
		{"wrong Deployment API version", []string{strings.Replace(deployment, "apps/v1", "apps/v1beta1", 1)}, "UNKNOWN", 2},
		{"wrong Deployment kind", []string{strings.Replace(deployment, "Deployment", "StatefulSet", 1)}, "UNKNOWN", 2},
		{"wrong Deployment namespace", []string{strings.Replace(deployment, `"namespace":"velero"`, `"namespace":"other"`, 1)}, "UNKNOWN", 2},
		{"wrong Deployment name", []string{strings.Replace(deployment, `"name":"velero"`, `"name":"other"`, 1)}, "UNKNOWN", 2},
		{"missing Deployment UID", []string{strings.Replace(deployment, `,"uid":"current-uid"`, "", 1)}, "UNKNOWN", 2},
		{"unavailable autoscaler", []string{deployment, ""}, "UNKNOWN", 2},
		{"malformed autoscaler", []string{deployment, `{"spec":`}, "UNKNOWN", 2},
		{"wrong autoscaler API version", []string{deployment, strings.Replace(vpa, "autoscaling.k8s.io/v1", "autoscaling.k8s.io/v1beta2", 1)}, "UNKNOWN", 2},
		{"wrong autoscaler kind", []string{deployment, strings.Replace(vpa, "VerticalPodAutoscaler", "HorizontalPodAutoscaler", 1)}, "UNKNOWN", 2},
		{"wrong autoscaler namespace", []string{deployment, strings.Replace(vpa, `"namespace":"velero"`, `"namespace":"other"`, 1)}, "UNKNOWN", 2},
		{"wrong autoscaler name", []string{deployment, strings.Replace(vpa, `"name":"velero-deployment"`, `"name":"other"`, 1)}, "UNKNOWN", 2},
		{"missing owner", []string{deployment, strings.Replace(vpa, owner, "", 1)}, "UNKNOWN", 2},
		{"stale owner UID", []string{deployment, strings.Replace(vpa, "current-uid", "stale-uid", 1)}, "UNKNOWN", 2},
		{"wrong owner kind", []string{deployment, strings.Replace(vpa, owner, strings.Replace(owner, "Deployment", "StatefulSet", 1), 1)}, "UNKNOWN", 2},
		{"multiple owners", []string{deployment, strings.Replace(vpa, owner, owner+","+owner, 1)}, "UNKNOWN", 2},
		{"wrong target API version", []string{deployment, strings.Replace(vpa, target, `{"apiVersion":"apps/v1beta1","kind":"Deployment","name":"velero"}`, 1)}, "UNKNOWN", 2},
		{"wrong target kind", []string{deployment, strings.Replace(vpa, target, `{"apiVersion":"apps/v1","kind":"StatefulSet","name":"velero"}`, 1)}, "UNKNOWN", 2},
		{"wrong target name", []string{deployment, strings.Replace(vpa, target, `{"apiVersion":"apps/v1","kind":"Deployment","name":"other"}`, 1)}, "UNKNOWN", 2},
		{"missing container policy", []string{deployment, strings.Replace(vpa, policy, "", 1)}, "UNKNOWN", 2},
		{"named container policy", []string{deployment, strings.Replace(vpa, `"containerName":"*"`, `"containerName":"velero"`, 1)}, "UNKNOWN", 2},
		{"multiple container policies", []string{deployment, strings.Replace(vpa, policy, policy+`,{"containerName":"velero","controlledValues":"RequestsAndLimits"}`, 1)}, "UNKNOWN", 2},
		{"disabled container policy", []string{deployment, strings.Replace(vpa, `"mode":"Auto"`, `"mode":"Off"`, 1)}, "UNKNOWN", 2},
		{"missing controlled values", []string{deployment, strings.Replace(vpa, `,"controlledValues":"RequestsOnly"`, "", 1)}, "UNKNOWN", 2},
		{"unknown controlled values", []string{deployment, strings.Replace(vpa, `"RequestsOnly"`, `"LimitsOnly"`, 1)}, "UNKNOWN", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			paths := []string{deploymentPath, vpaPath}
			reads := 0
			read := func(_ context.Context, path string) ([]byte, error) {
				if reads >= len(tc.responses) || path != paths[reads] {
					t.Fatalf("unexpected API target at read %d: %q", reads+1, path)
				}
				body := tc.responses[reads]
				reads++
				if body == "" {
					return nil, errEvidence
				}
				return []byte(body), nil
			}
			var out strings.Builder
			if got := checkVeleroVPAMode(t.Context(), read, &out); got != tc.code {
				t.Errorf("Velero VPA exit code = %d, want %d", got, tc.code)
			}
			if want := "velero_vpa_mode=" + tc.mode + "\n"; out.String() != want {
				t.Errorf("Velero VPA output = %q, want %q", out.String(), want)
			}
			if reads != len(tc.responses) {
				t.Errorf("Velero VPA read %d targets, want %d", reads, len(tc.responses))
			}
		})
	}
}

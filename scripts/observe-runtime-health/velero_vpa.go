package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
)

const (
	veleroDeploymentPath = "/apis/apps/v1/namespaces/velero/deployments/velero"
	veleroVPAPath        = "/apis/autoscaling.k8s.io/v1/namespaces/velero/verticalpodautoscalers/velero-deployment"
)

type veleroDeploymentReference struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Name       string `json:"name"`
}

func (ref veleroDeploymentReference) isVeleroServer() bool {
	return ref.APIVersion == "apps/v1" && ref.Kind == "Deployment" && ref.Name == "velero"
}

func checkVeleroVPAMode(ctx context.Context, read readFunc, out io.Writer) int {
	mode := veleroVPAMode(ctx, read)
	if _, err := fmt.Fprintf(out, "velero_vpa_mode=%s\n", mode); err != nil {
		return 2
	}
	switch mode {
	case "REQUESTS_ONLY":
		return 0
	case "REQUESTS_AND_LIMITS":
		return 3
	default:
		return 2
	}
}

func veleroVPAMode(ctx context.Context, read readFunc) string {
	var deployment struct {
		APIVersion string `json:"apiVersion"`
		Kind       string `json:"kind"`
		Metadata   struct {
			Name      string `json:"name"`
			Namespace string `json:"namespace"`
			UID       string `json:"uid"`
		} `json:"metadata"`
	}
	data, err := read(ctx, veleroDeploymentPath)
	if err != nil || json.Unmarshal(data, &deployment) != nil || deployment.APIVersion != "apps/v1" ||
		deployment.Kind != "Deployment" || deployment.Metadata.Namespace != "velero" ||
		deployment.Metadata.Name != "velero" || deployment.Metadata.UID == "" {
		return "UNKNOWN"
	}

	var vpa struct {
		APIVersion string `json:"apiVersion"`
		Kind       string `json:"kind"`
		Metadata   struct {
			Name            string `json:"name"`
			Namespace       string `json:"namespace"`
			OwnerReferences []struct {
				veleroDeploymentReference
				UID string `json:"uid"`
			} `json:"ownerReferences"`
		} `json:"metadata"`
		Spec struct {
			TargetRef      veleroDeploymentReference `json:"targetRef"`
			ResourcePolicy struct {
				ContainerPolicies []struct {
					ContainerName    string `json:"containerName"`
					Mode             string `json:"mode"`
					ControlledValues string `json:"controlledValues"`
				} `json:"containerPolicies"`
			} `json:"resourcePolicy"`
		} `json:"spec"`
	}
	data, err = read(ctx, veleroVPAPath)
	if err != nil || json.Unmarshal(data, &vpa) != nil || vpa.APIVersion != "autoscaling.k8s.io/v1" ||
		vpa.Kind != "VerticalPodAutoscaler" || vpa.Metadata.Namespace != "velero" ||
		vpa.Metadata.Name != "velero-deployment" || !vpa.Spec.TargetRef.isVeleroServer() {
		return "UNKNOWN"
	}
	owners := vpa.Metadata.OwnerReferences
	if len(owners) != 1 || !owners[0].isVeleroServer() || owners[0].UID != deployment.Metadata.UID {
		return "UNKNOWN"
	}
	policies := vpa.Spec.ResourcePolicy.ContainerPolicies
	if len(policies) != 1 || policies[0].ContainerName != "*" || (policies[0].Mode != "" && policies[0].Mode != "Auto") {
		return "UNKNOWN"
	}
	switch policies[0].ControlledValues {
	case "RequestsOnly":
		return "REQUESTS_ONLY"
	case "RequestsAndLimits":
		return "REQUESTS_AND_LIMITS"
	default:
		return "UNKNOWN"
	}
}

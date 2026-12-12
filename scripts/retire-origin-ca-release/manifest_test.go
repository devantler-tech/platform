package main

import (
	"strings"
	"testing"
)

const disabledDeployment = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: origin-ca-issuer
  namespace: cert-manager
spec:
  replicas: 0
`

func TestRetirementRequiresAnInactiveStatelessInstalledManifest(t *testing.T) {
	const service = `---
apiVersion: v1
kind: ServiceAccount
metadata:
  name: origin-ca-issuer
  namespace: cert-manager
`
	for _, trial := range []struct {
		name, manifest string
		want           bool
	}{
		{"disabled chart", disabledDeployment + service, true},
		{"active controller", strings.Replace(disabledDeployment, "replicas: 0", "replicas: 1", 1), false},
		{"other deployment", strings.Replace(disabledDeployment, "origin-ca-issuer", "cert-manager", 1), false},
		{"other namespace", strings.ReplaceAll(disabledDeployment, "cert-manager", "default"), false},
		{"PVC", disabledDeployment + strings.Replace(service, "kind: ServiceAccount", "kind: PersistentVolumeClaim", 1), false},
		{"cluster issuer", disabledDeployment + strings.Replace(service, "kind: ServiceAccount", "kind: ClusterIssuer", 1), false},
		{"retained object", disabledDeployment + strings.Replace(service, "namespace: cert-manager", "namespace: cert-manager\n  annotations:\n    helm.sh/resource-policy: keep", 1), false},
		{"delete hook", disabledDeployment + strings.Replace(service, "namespace: cert-manager", "namespace: cert-manager\n  annotations:\n    helm.sh/hook: pre-delete", 1), false},
		{"missing controller", service, false},
		{"duplicate controller", disabledDeployment + "---\n" + disabledDeployment, false},
		{"truncated manifest", disabledDeployment + "---\ninvalid: [", false},
	} {
		t.Run(trial.name, func(t *testing.T) {
			if (qualifyManifest(trial.manifest) == nil) != trial.want {
				t.Fatal("unexpected installed chart retirement admission")
			}
		})
	}
}

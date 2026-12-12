package main

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/yaml"
)

const (
	releaseName   = "origin-ca-issuer"
	releaseNS     = "cert-manager"
	releaseStored = "sh.helm.release.v1.origin-ca-issuer.v6"
	originGroup   = "cert-manager.k8s.cloudflare.com"
	chartDigest   = "sha256:ba4d5ca31a21c42e8ef728e4e0ebf719c63bbf6cd8e4eff303e0981b3d248aa1"
	releaseLimit  = 8 << 20
)

var errInstalledChart = errors.New("the installed inactive Origin CA release could not be verified")

func qualifyInstalledRelease(secret *unstructured.Unstructured) error {
	labels := secret.GetLabels()
	if secret.GetName() != releaseStored || secret.GetNamespace() != releaseNS || field(secret, "type") != "helm.sh/release.v1" ||
		labels["owner"] != "helm" || labels["name"] != releaseName || labels["status"] != "deployed" || labels["version"] != "6" ||
		secret.GetDeletionTimestamp() != nil {
		return errInstalledChart
	}
	stored, err := base64.StdEncoding.DecodeString(field(secret, "data", "release"))
	if err != nil {
		return errInstalledChart
	}
	gz, err := gzip.NewReader(base64.NewDecoder(base64.StdEncoding, bytes.NewReader(stored)))
	if err != nil {
		return errInstalledChart
	}
	defer func() { _ = gz.Close() }()
	data, err := io.ReadAll(io.LimitReader(gz, releaseLimit+1))
	if err != nil || len(data) > releaseLimit {
		return errInstalledChart
	}
	var release struct {
		Name, Namespace, Manifest string
		Version                   int
		Info                      struct{ Status string }
		Hooks                     []json.RawMessage
	}
	if json.Unmarshal(data, &release) != nil || release.Name != releaseName || release.Namespace != releaseNS ||
		release.Version != 6 || release.Info.Status != "deployed" || len(release.Hooks) != 0 {
		return errInstalledChart
	}
	return qualifyManifest(release.Manifest)
}

func qualifyManifest(manifest string) error {
	decoder := yaml.NewYAMLOrJSONDecoder(strings.NewReader(manifest), 4096)
	seen := map[string]bool{}
	for {
		var resource unstructured.Unstructured
		err := decoder.Decode(&resource)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return errInstalledChart
		}
		if len(resource.Object) == 0 {
			continue
		}
		key := resource.GetKind() + "/" + resource.GetName()
		if seen[key] || resource.GetAnnotations()["helm.sh/hook"] != "" || resource.GetAnnotations()["helm.sh/resource-policy"] != "" ||
			!safeChartResource(&resource, key) {
			return errInstalledChart
		}
		seen[key] = true
	}
	if !seen["Deployment/"+releaseName] {
		return errInstalledChart
	}
	return nil
}

func safeChartResource(resource *unstructured.Unstructured, key string) bool {
	switch key {
	case "Deployment/" + releaseName:
		replicas, found, err := unstructured.NestedInt64(resource.Object, "spec", "replicas")
		return resource.GetAPIVersion() == "apps/v1" && inReleaseNamespace(resource) && found && err == nil && replicas == 0
	case "ServiceAccount/" + releaseName:
		return resource.GetAPIVersion() == "v1" && inReleaseNamespace(resource)
	case "ClusterRole/origin-ca-issuer-controller", "ClusterRole/cert-manager-controller-approve:cert-manager-k8s-cloudflare-com",
		"ClusterRoleBinding/origin-ca-issuer-controller", "ClusterRoleBinding/cert-manager-controller-approve:cert-manager-k8s-cloudflare-com":
		return resource.GetAPIVersion() == "rbac.authorization.k8s.io/v1" && resource.GetNamespace() == ""
	default:
		return false
	}
}

func inReleaseNamespace(resource *unstructured.Unstructured) bool {
	return resource.GetNamespace() == "" || resource.GetNamespace() == releaseNS
}

func field(resource *unstructured.Unstructured, path ...string) string {
	value, _, _ := unstructured.NestedString(resource.Object, path...)
	return value
}

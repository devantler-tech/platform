package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"reflect"

	"github.com/devantler-tech/platform/internal/strictjson"
	kyaml "k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/yaml"
)

const runtimePlatformChart = "longhorn-platform"
const runtimePlatformChartDigest = "sha256:9f251923c9c104c7376867f19b1d1312829b7230bd6318e20b7bcc970ae5fa72"
const runtimePlatformManagerTag = "v1.13.1-platform.50@sha256:98acdcee01a4b543f09049d4699a18ef1c60254713438159925162314d0c0159"

// Inspect the effective controllers render, rather than a patch that might not
// be included. Unknown indirection holds publication; it is never a stock-image
// fallback. The reviewed chart has only security-context post-render patches.
func runtimePublicationCandidate(data []byte) (string, error) {
	documents, err := runtimePublicationDocuments(data)
	if err != nil {
		return "", err
	}
	var release object
	var repository, platformChart bool
	for _, o := range documents {
		if text(o, "metadata", "namespace") == "longhorn-system" {
			name := text(o, "metadata", "name")
			switch text(o, "kind") {
			case "Setting":
				switch name {
				case "default-instance-manager-image", "v1-data-engine", "v2-data-engine":
					return "", errRuntimePublication
				}
			case "ConfigMap":
				if name == "longhorn-default-setting" {
					return "", errRuntimePublication
				}
			}
		}
		if text(o, "kind") == "HelmRepository" && text(o, "metadata", "namespace") == "longhorn-system" && text(o, "metadata", "name") == "longhorn" {
			spec, ok := value(o, "spec").(object)
			if repository || !ok || text(o, "apiVersion") != "source.toolkit.fluxcd.io/v1" || text(spec, "url") != "https://charts.longhorn.io" || !runtimeOnlyKeys(spec, "url", "interval", "timeout") {
				return "", errRuntimePublication
			}
			repository = true
		}
		if text(o, "kind") == "OCIRepository" && text(o, "metadata", "namespace") == "longhorn-system" &&
			text(o, "metadata", "name") == runtimePlatformChart {
			if platformChart || !runtimePublicationPlatformSource(o) {
				return "", errRuntimePublication
			}
			platformChart = true
		}
		if text(o, "kind") != "HelmRelease" || text(o, "metadata", "name") != "longhorn" || text(o, "metadata", "namespace") != "longhorn-system" {
			continue
		}
		if release != nil {
			return "", errRuntimePublication
		}
		release = o
	}
	referencesPlatform := value(release, "spec", "chartRef") != nil
	if release == nil || referencesPlatform != platformChart || (!referencesPlatform && !repository) {
		return "", errRuntimePublication
	}
	return runtimePublicationRelease(release, referencesPlatform)
}

func runtimePublicationPlatformSource(o object) bool {
	return text(o, "apiVersion") == "source.toolkit.fluxcd.io/v1" && reflect.DeepEqual(value(o, "spec"), object{
		"interval": "10m",
		"url":      "oci://ghcr.io/devantler-tech/platform-charts/longhorn",
		"ref":      object{"digest": runtimePlatformChartDigest},
		"layerSelector": object{
			"mediaType": "application/vnd.cncf.helm.chart.content.v1.tar+gzip",
			"operation": "copy",
		},
		"verify": object{
			"provider": "cosign",
			"matchOIDCIdentity": []any{object{
				"issuer":  `^https://token\.actions\.githubusercontent\.com$`,
				"subject": `^https://github\.com/devantler-tech/platform/\.github/workflows/publish-longhorn-v2-only\.yaml@refs/heads/main$`,
			}},
		},
	})
}

func runtimePublicationDocuments(data []byte) ([]object, error) {
	documents, err := runtimeYAMLDocuments(data)
	if err != nil {
		return nil, err
	}
	var result []object
	for _, encoded := range documents {
		var o object
		if json.Unmarshal(encoded, &o) != nil || o == nil {
			return nil, errRuntimePublication
		}
		result = append(result, o)
	}
	return result, nil
}

func runtimeYAMLDocuments(data []byte) ([][]byte, error) {
	if len(data) == 0 || len(data) > 16<<20 {
		return nil, errRuntimePublication
	}
	reader := kyaml.NewYAMLReader(bufio.NewReader(bytes.NewReader(data)))
	var result [][]byte
	for {
		raw, err := reader.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, errRuntimePublication
		}
		encoded, err := yaml.YAMLToJSONStrict(raw)
		if err != nil || strictjson.Validate(encoded, nil) != nil {
			return nil, errRuntimePublication
		}
		// YAMLReader exposes comments preceding an initial document marker
		// as an empty document. Empty documents have no declarative effect.
		if bytes.Equal(bytes.TrimSpace(encoded), []byte("null")) {
			continue
		}
		result = append(result, encoded)
	}
	if len(result) == 0 {
		return nil, errRuntimePublication
	}
	return result, nil
}

func runtimePublicationRelease(o object, platformChart bool) (string, error) {
	refused := func() (string, error) { return "", errRuntimePublication }
	if text(o, "apiVersion") != "helm.toolkit.fluxcd.io/v2" {
		return refused()
	}
	if platformChart {
		if value(o, "spec", "chart") != nil || !runtimePublicationPlatformRelease(o) {
			return refused()
		}
	} else if !runtimePublicationHelmSource(o) {
		return refused()
	}
	if preserve := value(o, "spec", "upgrade", "preserveValues"); preserve != nil && preserve != false {
		return refused()
	}
	for _, path := range [][]string{{"spec", "values"}, {"spec", "values", "defaultSettings"}, {"spec", "upgrade"}} {
		if raw := value(o, path...); raw != nil {
			if _, ok := raw.(object); !ok {
				return refused()
			}
		}
	}
	for _, path := range [][]string{{"spec", "kubeConfig"}, {"spec", "commonMetadata"},
		{"spec", "chart", "spec", "valuesFiles"}, {"spec", "values", "namespaceOverride"},
		{"spec", "values", "global"}, {"spec", "values", "privateRegistry"}, {"spec", "values", "defaultSettings", "defaultInstanceManagerImage"}} {
		if value(o, path...) != nil {
			return refused()
		}
	}
	for _, path := range [][]string{{"spec", "targetNamespace"}, {"spec", "storageNamespace"}, {"spec", "releaseName"}, {"spec", "chart", "spec", "sourceRef", "namespace"}} {
		v := value(o, path...)
		expected := "longhorn-system"
		if path[len(path)-1] == "releaseName" {
			expected = "longhorn"
		}
		if v != nil && v != "" && v != expected {
			return refused()
		}
	}
	if v := value(o, "spec", "valuesFrom"); v != nil {
		refs, ok := v.([]any)
		if !ok || len(refs) != 0 {
			return refused()
		}
	}
	if !runtimeSecurityPostRenderers(value(o, "spec", "postRenderers"), platformChart) {
		return refused()
	}
	image := runtimeStockImage
	if v := value(o, "spec", "values", "image"); v != nil {
		// Other chart images are outside this selector; each intermediate level
		// must still be a mapping, so malformed overrides cannot look absent.
		images, ok := v.(object)
		if !ok {
			return refused()
		}
		if raw, exists := images["longhorn"]; exists {
			longhorn, ok := raw.(object)
			if !ok {
				return refused()
			}
			if raw, exists := longhorn["instanceManager"]; exists {
				im, ok := raw.(object)
				if !ok || !runtimeOnlyKeys(im, "registry", "repository", "tag") || len(im) != 3 {
					return refused()
				}
				image = text(im, "registry") + "/" + text(im, "repository") + ":" + text(im, "tag")
			}
		}
	}
	if image != runtimeStockImage && (platformChart || image != runtimeRetirementImage) {
		return refused()
	}
	v1 := value(o, "spec", "values", "defaultSettings", "v1DataEngine")
	switch v1 {
	case nil, true:
		return image, nil
	case false:
		if platformChart && text(o, "spec", "values", "dataEngineMode") == "v2-only" {
			return runtimePlatformV2OnlyPublication, nil
		}
		if platformChart {
			return runtimePlatformV1DisabledPublication, nil
		}
	}
	return refused()
}

func runtimePublicationHelmSource(o object) bool {
	kind := value(o, "spec", "chart", "kind")
	return (kind == nil || kind == "HelmChart") &&
		text(o, "spec", "chart", "spec", "chart") == "longhorn" &&
		text(o, "spec", "chart", "spec", "version") == "1.13.1" &&
		text(o, "spec", "chart", "spec", "sourceRef", "kind") == "HelmRepository" &&
		text(o, "spec", "chart", "spec", "sourceRef", "name") == "longhorn"
}

func runtimePublicationPlatformRelease(o object) bool {
	// This signed chart pins the instance-manager default. Its manager can run V1 until
	// Longhorn is told to run V2 only, which needs V1 to be off.
	v1, v1Specified := value(o, "spec", "values", "defaultSettings", "v1DataEngine").(bool)
	mode := text(o, "spec", "values", "dataEngineMode")
	return reflect.DeepEqual(value(o, "spec", "chartRef"), object{"kind": "OCIRepository", "name": runtimePlatformChart}) &&
		(mode == "v1-capable" || (mode == "v2-only" && !v1)) &&
		v1Specified &&
		value(o, "spec", "values", "defaultSettings", "v2DataEngine") == true &&
		text(o, "spec", "postRenderStrategy") == "combined" &&
		reflect.DeepEqual(value(o, "spec", "values", "longhornManager", "updateStrategy"), object{
			"type": "RollingUpdate", "rollingUpdate": object{"maxUnavailable": float64(1)},
		}) &&
		reflect.DeepEqual(value(o, "spec", "values", "image", "longhorn", "manager"), object{
			"registry": "ghcr.io", "repository": "devantler-tech/platform-longhorn-manager", "tag": runtimePlatformManagerTag,
		})
}

func runtimeOnlyKeys(o object, keys ...string) bool {
	for key := range o {
		found := false
		for _, allowed := range keys {
			found = found || key == allowed
		}
		if !found {
			return false
		}
	}
	return true
}

func runtimeSecurityPostRenderers(raw any, platformChart bool) bool {
	if raw == nil {
		return !platformChart
	}
	renderers, ok := raw.([]any)
	if !ok {
		return false
	}
	rootPatches := map[string]int{}
	for _, raw := range renderers {
		renderer, ok := raw.(object)
		kustomize, kok := value(renderer, "kustomize").(object)
		patches, pok := value(kustomize, "patches").([]any)
		if !ok || !kok || !pok || !runtimeOnlyKeys(renderer, "kustomize") || !runtimeOnlyKeys(kustomize, "patches") {
			return false
		}
		for _, raw := range patches {
			patch, ok := raw.(object)
			target, tok := value(patch, "target").(object)
			var document object
			encoded, err := runtimeSingleYAML([]byte(text(patch, "patch")))
			if !ok || !tok || !runtimeOnlyKeys(patch, "target", "patch") ||
				err != nil || strictjson.Validate(encoded, nil) != nil || json.Unmarshal(encoded, &document) != nil ||
				!runtimeSecurityPatch(document, target, platformChart) {
				return false
			}
			if text(target, "group") != "" {
				rootPatches[text(target, "name")]++
			}
		}
	}
	return !platformChart || (rootPatches["longhorn-manager"] == 1 && rootPatches["longhorn-pre-upgrade"] == 1)
}

func runtimeSingleYAML(data []byte) ([]byte, error) {
	documents, err := runtimeYAMLDocuments(data)
	if err != nil || len(documents) != 1 {
		return nil, errRuntimePublication
	}
	return documents[0], nil
}

func runtimeSecurityPatch(o, target object, platformChart bool) bool {
	api := "apps/v1"
	rootPatch := !runtimeOnlyKeys(target, "kind", "name")
	if rootPatch {
		if !platformChart {
			return false
		}
		switch {
		case reflect.DeepEqual(target, object{"group": "apps", "version": "v1", "kind": "DaemonSet", "name": "longhorn-manager"}):
		case reflect.DeepEqual(target, object{"group": "batch", "version": "v1", "kind": "Job", "name": "longhorn-pre-upgrade"}):
			api = "batch/v1"
		default:
			return false
		}
	}
	metadata, mok := value(o, "metadata").(object)
	spec, sok := value(o, "spec").(object)
	template, tok := value(spec, "template").(object)
	pod, pok := value(template, "spec").(object)
	if !mok || !sok || !tok || !pok || text(o, "apiVersion") != api || text(o, "kind") != text(target, "kind") ||
		text(metadata, "name") == "" || text(metadata, "name") != text(target, "name") ||
		!runtimeOnlyKeys(o, "apiVersion", "kind", "metadata", "spec") || !runtimeOnlyKeys(metadata, "name") ||
		!runtimeOnlyKeys(spec, "template") || !runtimeOnlyKeys(template, "spec") || !runtimeOnlyKeys(pod, "securityContext", "containers", "initContainers") {
		return false
	}
	if rootPatch {
		return reflect.DeepEqual(pod, object{"containers": []any{object{
			"name":            text(target, "name"),
			"securityContext": object{"runAsUser": float64(0), "runAsGroup": float64(0)},
		}}})
	}
	if raw, exists := pod["securityContext"]; exists {
		if _, ok := raw.(object); !ok {
			return false
		}
	}
	for _, field := range []string{"containers", "initContainers"} {
		if raw, exists := pod[field]; exists {
			containers, ok := raw.([]any)
			if !ok {
				return false
			}
			for _, raw := range containers {
				container, ok := raw.(object)
				_, security := value(container, "securityContext").(object)
				if !ok || !security || text(container, "name") == "" || !runtimeOnlyKeys(container, "name", "securityContext") {
					return false
				}
			}
		}
	}
	return true
}

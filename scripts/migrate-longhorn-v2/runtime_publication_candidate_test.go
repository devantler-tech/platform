package main

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func runtimePublicationManifestFixture() object {
	return object{"apiVersion": "helm.toolkit.fluxcd.io/v2", "kind": "HelmRelease",
		"metadata": object{"name": "longhorn", "namespace": "longhorn-system"},
		"spec":     object{"chart": object{"spec": object{"chart": "longhorn", "version": "1.13.1", "sourceRef": object{"kind": "HelmRepository", "name": "longhorn"}}}, "values": object{}}}
}

func runtimePublicationStreamFixture(t *testing.T, manifest object) []byte {
	t.Helper()
	raw, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	return append(raw, []byte("\n---\napiVersion: source.toolkit.fluxcd.io/v1\nkind: HelmRepository\nmetadata: {name: longhorn, namespace: longhorn-system}\nspec: {url: 'https://charts.longhorn.io'}\n")...)
}

func TestRuntimePublicationCandidateRejectsIndirectOrAmbiguousImageSelection(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		change     func(object)
	}{
		{"chart defaults", runtimeStockImage, nil},
		{"stock V2-only setting", "", func(o object) {
			valueObject(o, "spec", "values")["defaultSettings"] = object{"v1DataEngine": false, "v2DataEngine": true}
		}},
		{"both engines disabled", "", func(o object) {
			valueObject(o, "spec", "values")["defaultSettings"] = object{"v1DataEngine": false, "v2DataEngine": false}
		}},
		{"indirect V1 setting", "", func(o object) {
			valueObject(o, "spec", "values")["defaultSettings"] = object{"v1DataEngine": "${engine_v1}", "v2DataEngine": true}
		}},
		{"reviewed immutable image", runtimeRetirementImage, func(o object) {
			valueObject(o, "spec", "values")["image"] = object{"longhorn": object{"instanceManager": object{
				"registry": "ghcr.io", "repository": "devantler-tech/platform-longhorn-instance-manager",
				"tag": "v1.13.0-retirement.1-591ed0ccebd032c4d9705c356c267e724b30e2a9-1@sha256:4f7c2ff5666c6ce1ccab78a5e8c5c108147b12b80729303b9f1d91dfb9ee9cd7"}}}
		}},
		{"empty values references", runtimeStockImage, func(o object) { valueObject(o, "spec")["valuesFrom"] = []any{} }},
		{"external values override", "", func(o object) {
			valueObject(o, "spec")["valuesFrom"] = []any{object{"kind": "ConfigMap", "name": "override", "targetPath": "image.longhorn.instanceManager.tag"}}
		}},
		{"registry override", "", func(o object) {
			valueObject(o, "spec", "values")["global"] = object{"imageRegistry": "unreviewed.example"}
		}},
		{"private registry override", "", func(o object) {
			valueObject(o, "spec", "values")["privateRegistry"] = object{"registryUrl": "unreviewed.example"}
		}},
		{"unreviewed tag", "", func(o object) {
			valueObject(o, "spec", "values")["image"] = object{"longhorn": object{"instanceManager": object{"tag": "latest"}}}
		}},
		{"nonliteral tag", "", func(o object) {
			valueObject(o, "spec", "values")["image"] = object{"longhorn": object{"instanceManager": object{"tag": "${image_tag}"}}}
		}},
		{"malformed values", "", func(o object) { valueObject(o, "spec")["values"] = "indirect" }},
		{"malformed default settings", "", func(o object) { valueObject(o, "spec", "values")["defaultSettings"] = "indirect" }},
		{"preserved release values", "", func(o object) { valueObject(o, "spec")["upgrade"] = object{"preserveValues": true} }},
		{"alternate chart producer", "", func(o object) { valueObject(o, "spec", "chart")["kind"] = "OCIRepository" }},
		{"redirected release", "", func(o object) { valueObject(o, "spec")["targetNamespace"] = "other" }},
		{"different chart", "", func(o object) { valueObject(o, "spec", "chart", "spec")["version"] = "1.13.0" }},
		{"different values file", "", func(o object) { valueObject(o, "spec", "chart", "spec")["valuesFiles"] = []any{"override.yaml"} }},
		{"namespace override", "", func(o object) { valueObject(o, "spec", "values")["namespaceOverride"] = "other" }},
		{"alternate source", "", func(o object) { valueObject(o, "spec", "chart", "spec", "sourceRef")["kind"] = "GitRepository" }},
		{"manager image post-render override", "", func(o object) {
			valueObject(o, "spec")["postRenderers"] = []any{object{"kustomize": object{"patches": []any{object{
				"target": object{"kind": "DaemonSet", "name": "longhorn-manager"},
				"patch":  "- op: add\n  path: /spec/template/spec/containers/0/env/-\n  value: {name: DEFAULT_INSTANCE_MANAGER_IMAGE, value: unreviewed/image:latest}\n",
			}}}}}
		}},
		{"security-only post-render", runtimeStockImage, func(o object) {
			valueObject(o, "spec")["postRenderers"] = []any{object{"kustomize": object{"patches": []any{object{
				"target": object{"kind": "DaemonSet", "name": "longhorn-manager"},
				"patch":  "apiVersion: apps/v1\nkind: DaemonSet\nmetadata: {name: longhorn-manager}\nspec:\n  template:\n    spec:\n      securityContext: {fsGroupChangePolicy: OnRootMismatch}\n      containers:\n        - name: longhorn-manager\n          securityContext: {seLinuxOptions: {}}\n",
			}}}}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manifest := runtimePublicationManifestFixture()
			if tc.change != nil {
				tc.change(manifest)
			}
			raw := runtimePublicationStreamFixture(t, manifest)
			got, err := runtimePublicationCandidate(raw)
			if tc.want == "" {
				if err == nil || got != "" {
					t.Fatal("ambiguous image selection was accepted")
				}
			} else if err != nil || got != tc.want {
				t.Fatalf("candidate image = %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}

func TestRuntimePublicationChartSourceMustBeUnambiguous(t *testing.T) {
	raw := runtimePublicationStreamFixture(t, runtimePublicationManifestFixture())
	for _, data := range [][]byte{
		[]byte(strings.ReplaceAll(string(raw), "https://charts.longhorn.io", "https://unreviewed.example")),
		append(append([]byte{}, raw...), []byte("\n---\napiVersion: source.toolkit.fluxcd.io/v1\nkind: HelmRepository\nmetadata: {name: longhorn, namespace: longhorn-system}\nspec: {url: 'https://charts.longhorn.io'}\n")...),
		[]byte(strings.ReplaceAll(string(raw), "spec: {url:", "spec: {secretRef: {name: indirect}, url:")),
	} {
		if got, err := runtimePublicationCandidate(data); err == nil || got != "" {
			t.Fatal("ambiguous chart source accepted")
		}
	}
}

func TestRuntimePublicationCandidateRejectsIncompleteStreams(t *testing.T) {
	raw, err := json.Marshal(runtimePublicationManifestFixture())
	if err != nil {
		t.Fatal(err)
	}
	for _, data := range [][]byte{nil, []byte("kind: ["), []byte("kind: HelmRelease\nkind: Other\n"), append(append(raw, []byte("\n---\n")...), raw...),
		append(append(raw, []byte("\n---\n")...), []byte("apiVersion: longhorn.io/v1beta2\nkind: Setting\nmetadata: {name: default-instance-manager-image, namespace: longhorn-system}\nvalue: unreviewed/image:latest\n")...)} {
		if got, err := runtimePublicationCandidate(data); err == nil || got != "" {
			t.Fatal("missing, duplicated or indirect runtime declaration accepted")
		}
	}
}

func TestRuntimePublicationAcceptsOnlyThePinnedCoexistenceChart(t *testing.T) {
	source, err := os.ReadFile("../../k8s/bases/components/longhorn-platform-runtime/oci-repository.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		change func(release object) []byte
		want   string
	}{
		{name: "signed chart and stock instance manager", want: runtimeStockImage},
		{name: "both chart sources configured", change: func(release object) []byte {
			valueObject(release, "spec")["chart"] = value(runtimePublicationManifestFixture(), "spec", "chart")
			return source
		}},
		{name: "unbound reference", change: func(release object) []byte {
			valueObject(release, "spec", "chartRef")["name"] = "foreign-chart"
			return source
		}},
		{name: "missing OCI source", change: func(object) []byte { return nil }},
		{name: "duplicate OCI source", change: func(object) []byte {
			return append(append([]byte{}, source...), source...)
		}},
		{name: "mutable chart", change: func(object) []byte {
			return []byte(strings.ReplaceAll(string(source), "digest: "+runtimePlatformChartDigest, "tag: latest"))
		}},
		{name: "foreign digest", change: func(object) []byte {
			return []byte(strings.ReplaceAll(string(source), runtimePlatformChartDigest, "sha256:"+strings.Repeat("a", 64)))
		}},
		{name: "foreign signing workflow", change: func(object) []byte {
			return []byte(strings.ReplaceAll(string(source), "publish-longhorn-v2-only", "ci"))
		}},
		{name: "unreviewed manager digest", change: func(release object) []byte {
			valueObject(release, "spec", "values", "image", "longhorn", "manager")["tag"] = "latest"
			return source
		}},
		{name: "indirect instance manager", change: func(release object) []byte {
			valueObject(release, "spec", "values", "defaultSettings")["defaultInstanceManagerImage"] = "unreviewed/image:latest"
			return source
		}},
		{name: "v1 disabled", change: func(release object) []byte {
			valueObject(release, "spec", "values", "defaultSettings")["v1DataEngine"] = false
			return source
		}, want: "platform-v1-disabled"},
		{name: "v2 only", change: func(release object) []byte {
			values := valueObject(release, "spec", "values")
			values["dataEngineMode"], values["defaultSettings"] = "v2-only", object{"v1DataEngine": false, "v2DataEngine": true}
			return source
		}, want: "platform-v2-only"},
		{name: "v2 only with v1 still on", change: func(release object) []byte {
			valueObject(release, "spec", "values")["dataEngineMode"] = "v2-only"
			return source
		}},
		{name: "v2 only without a v1 setting", change: func(release object) []byte {
			values := valueObject(release, "spec", "values")
			values["dataEngineMode"], values["defaultSettings"] = "v2-only", object{"v2DataEngine": true}
			return source
		}},
		{name: "unknown mode", change: func(release object) []byte {
			values := valueObject(release, "spec", "values")
			values["dataEngineMode"], values["defaultSettings"] = "v1-only", object{"v1DataEngine": false, "v2DataEngine": true}
			return source
		}},
		{name: "v1 disabled and v2 disabled", change: func(release object) []byte {
			valueObject(release, "spec", "values")["defaultSettings"] = object{"v1DataEngine": false, "v2DataEngine": false}
			return source
		}},
		{name: "v1 setting unresolved", change: func(release object) []byte {
			valueObject(release, "spec", "values", "defaultSettings")["v1DataEngine"] = "false"
			return source
		}},
		{name: "hook excluded", change: func(release object) []byte {
			valueObject(release, "spec")["postRenderStrategy"] = "nohooks"
			return source
		}},
		{name: "missing hook identity patch", change: func(release object) []byte {
			patches := value(value(release, "spec", "postRenderers").([]any)[0].(object), "kustomize", "patches").([]any)
			valueObject(value(release, "spec", "postRenderers").([]any)[0].(object), "kustomize")["patches"] = patches[:1]
			return source
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			release := runtimePublicationPlatformManifestFixture()
			candidateSource := source
			if tc.change != nil {
				candidateSource = tc.change(release)
			}
			render := append(runtimePublicationStreamFixture(t, release), candidateSource...)
			got, err := runtimePublicationCandidate(render)
			if tc.want != "" {
				if err != nil || got != tc.want {
					t.Fatalf("the pinned profile returned image=%q, error=%v, want %q", got, err, tc.want)
				}
			} else if err == nil || got != "" {
				t.Fatal("an unreviewed OCI chart configuration was accepted")
			}
		})
	}
}

func runtimePublicationPlatformManifestFixture() object {
	release := runtimePublicationManifestFixture()
	spec := valueObject(release, "spec")
	delete(spec, "chart")
	spec["chartRef"] = object{"kind": "OCIRepository", "name": runtimePlatformChart}
	spec["postRenderStrategy"] = "combined"
	spec["values"] = object{
		"dataEngineMode":  "v1-capable",
		"defaultSettings": object{"v1DataEngine": true, "v2DataEngine": true},
		"longhornManager": object{"updateStrategy": object{
			"type": "RollingUpdate", "rollingUpdate": object{"maxUnavailable": float64(1)},
		}},
		"image": object{"longhorn": object{"manager": object{
			"registry": "ghcr.io", "repository": "devantler-tech/platform-longhorn-manager", "tag": runtimePlatformManagerTag,
		}}},
	}
	rootPatch := func(group, kind, name string) object {
		return object{
			"target": object{"group": group, "version": "v1", "kind": kind, "name": name},
			"patch": "apiVersion: " + group + "/v1\nkind: " + kind + "\nmetadata: {name: " + name + "}\n" +
				"spec: {template: {spec: {containers: [{name: " + name + ", securityContext: {runAsUser: 0, runAsGroup: 0}}]}}}\n",
		}
	}
	spec["postRenderers"] = []any{object{"kustomize": object{"patches": []any{
		rootPatch("apps", "DaemonSet", "longhorn-manager"),
		rootPatch("batch", "Job", "longhorn-pre-upgrade"),
	}}}}
	return release
}

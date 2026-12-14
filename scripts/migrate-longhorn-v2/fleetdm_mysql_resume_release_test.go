package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"sort"
	"strings"
	"testing"
)

func TestFleetDMResumeBindsEveryRequiredProductionRoot(t *testing.T) {
	digest := "sha256:" + strings.Repeat("a", 64)
	uid := "a765a4ef-6b13-44c2-9204-e4e764ad4f5c"
	const ns = "flux-system"
	generation := float64(3)
	metadata := func(name string) object {
		return object{"name": name, "namespace": ns, "uid": uid, "generation": generation, "resourceVersion": "132"}
	}
	conditions := func(kind string) object {
		return object{"type": kind, "status": "True", "observedGeneration": generation}
	}
	for _, mode := range []string{"converged", "unverified source", "source drift", "stale infrastructure", "suspended bootstrap", "unknown artifact", "unhealthy provider", "degraded database", "failed archiving"} {
		t.Run(mode, func(t *testing.T) {
			source := object{"apiVersion": "source.toolkit.fluxcd.io/v1", "kind": "OCIRepository", "metadata": metadata(ns),
				"spec": object{"url": "oci://ghcr.io/devantler-tech/platform/manifests", "verify": object{"provider": "cosign"}},
				"status": object{"artifact": object{"revision": "latest@" + digest},
					"observedGeneration": generation, "conditions": []any{conditions("Ready"), conditions("SourceVerified")}}}
			roots := map[string]string{
				"flux-system": "./clusters/prod", "bootstrap": "clusters/prod/bootstrap",
				"infrastructure-controllers": "providers/hetzner/infrastructure/controllers", "infrastructure": "providers/hetzner/infrastructure",
				"apps": "providers/hetzner/apps",
			}
			readSource := 0
			c := client{context: "admin@prod", run: func(_ context.Context, data []byte, executable string, args ...string) ([]byte, error) {
				if executable != "kubectl" || len(data) != 0 || len(args) < 5 || args[2] != "get" {
					t.Fatal("the runtime verification must only read")
				}
				name := args[4]
				switch args[3] {
				case "ocirepositories.source.toolkit.fluxcd.io":
					readSource++
					if mode == "unverified source" {
						valueObject(source, "spec", "verify")["provider"] = "notation"
					}
					if mode == "source drift" && readSource > 1 || mode == "unknown artifact" {
						valueObject(source, "status", "artifact")["revision"] = "latest@sha256:" + strings.Repeat("c", 64)
					}
					return json.Marshal(source)
				case "kustomizations.kustomize.toolkit.fluxcd.io":
					path := roots[name]
					if path == "" {
						t.Fatal("an unexpected production root was read")
					}
					root := object{"apiVersion": "kustomize.toolkit.fluxcd.io/v1", "kind": "Kustomization", "metadata": metadata(name),
						"spec": object{"path": path, "sourceRef": object{"name": ns, "kind": "OCIRepository"}},
						"status": object{"lastAttemptedRevision": "latest@" + digest, "lastAppliedRevision": "latest@" + digest,
							"observedGeneration": generation, "conditions": []any{conditions("Ready")}}}
					if mode == "stale infrastructure" && name == "infrastructure" {
						valueObject(root, "status")["lastAppliedRevision"] = "latest@sha256:" + strings.Repeat("d", 64)
					}
					if mode == "suspended bootstrap" && name == "bootstrap" {
						valueObject(root, "spec")["suspend"] = true
					}
					return json.Marshal(root)
				case "providers.pkg.crossplane.io":
					provider := object{"apiVersion": "pkg.crossplane.io/v1", "kind": "Provider",
						"metadata": object{"name": name, "uid": uid, "resourceVersion": "132"},
						"status":   object{"conditions": []any{conditions("Healthy")}}}
					if mode == "unhealthy provider" {
						valueObject(provider, "status")["conditions"] = []any{}
					}
					return json.Marshal(provider)
				case "clusters.postgresql.cnpg.io":
					if len(args) < 7 || !strings.HasPrefix(args[6], "--namespace=") {
						return nil, errors.New("missing database namespace")
					}
					clusterMeta := metadata(name)
					clusterMeta["namespace"] = strings.TrimPrefix(args[6], "--namespace=")
					cluster := object{"apiVersion": "postgresql.cnpg.io/v1", "kind": "Cluster", "metadata": clusterMeta,
						"spec":   object{"instances": 2, "plugins": []any{object{"isWALArchiver": true}}},
						"status": object{"readyInstances": 2, "conditions": []any{conditions("Ready"), conditions("ContinuousArchiving")}}}
					if mode == "degraded database" {
						valueObject(cluster, "status")["readyInstances"] = 1
					}
					if mode == "failed archiving" {
						valueObject(cluster, "status")["conditions"] = []any{conditions("Ready")}
					}
					return json.Marshal(cluster)
				default:
					return nil, errors.New("unreviewed read")
				}
			}}
			err := c.verifyFleetDMResumeRelease(t.Context(), digest)
			if (err == nil) != (mode == "converged") {
				t.Fatalf("unexpected production qualification: %v", err)
			}
		})
	}
}

func TestStorageHealthTargetsMatchApplicationOperations(t *testing.T) {
	raw, err := os.ReadFile("../../k8s/clusters/prod/flux-kustomization-infrastructure-operations.yaml")
	if err != nil {
		t.Fatal(err)
	}
	rendered, err := runtimeSingleYAML(raw)
	if err != nil {
		t.Fatal(err)
	}
	var stage object
	if err := json.Unmarshal(rendered, &stage); err != nil {
		t.Fatal(err)
	}
	var fromFlux, fromStorage []string
	checks, _ := value(stage, "spec", "healthChecks").([]any)
	for _, entry := range checks {
		check, _ := entry.(object)
		switch text(check, "kind") {
		case "Provider":
			fromFlux = append(fromFlux, text(check, "name"))
		case "Cluster":
			fromFlux = append(fromFlux, text(check, "namespace")+"/"+text(check, "name"))
		}
	}
	fromStorage = append(fromStorage, platformStorageProviders...)
	for _, database := range platformStorageDatabases {
		fromStorage = append(fromStorage, database.Namespace+"/"+database.Name)
	}
	sort.Strings(fromFlux)
	sort.Strings(fromStorage)
	if !reflect.DeepEqual(fromFlux, fromStorage) {
		t.Errorf("Flux operations and the guarded storage preflight check different resources: %v vs %v", fromFlux, fromStorage)
	}
}

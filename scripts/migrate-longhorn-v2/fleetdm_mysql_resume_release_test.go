package main

import (
	"context"
	"encoding/json"
	"errors"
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
	for _, mode := range []string{"converged", "unverified source", "source drift", "stale infrastructure", "suspended bootstrap", "unknown artifact"} {
		t.Run(mode, func(t *testing.T) {
			source := object{"apiVersion": "source.toolkit.fluxcd.io/v1", "kind": "OCIRepository", "metadata": metadata(ns),
				"spec": object{"url": "oci://ghcr.io/devantler-tech/platform/manifests", "verify": object{"provider": "cosign"}},
				"status": object{"artifact": object{"revision": "latest@" + digest},
					"observedGeneration": generation, "conditions": []any{conditions("Ready"), conditions("SourceVerified")}}}
			roots := map[string]string{
				"flux-system": "./clusters/prod", "bootstrap": "clusters/prod/bootstrap",
				"infrastructure-controllers": "providers/hetzner/infrastructure/controllers", "infrastructure": "providers/hetzner/infrastructure",
				"apps-platform-health": "providers/hetzner/health", "infrastructure-tests": "providers/hetzner/infrastructure/tests",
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

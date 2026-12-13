package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

func TestHandoffOnlyChangesMetadata(t *testing.T) {
	tests := []struct {
		name        string
		phase       string
		protection  string
		oldEntries  int
		newEntries  int
		stale       bool
		fullSecret  bool
		changedUID  bool
		wantSuccess bool
		wantPatch   []operation
	}{
		{
			name: "protect", phase: "protect", oldEntries: 1, wantSuccess: true,
			wantPatch: []operation{{Op: "add", Path: "/metadata/annotations/kustomize.toolkit.fluxcd.io~1prune", Value: "disabled"}},
		},
		{name: "already protected", phase: "protect", oldEntries: 1, protection: "disabled", wantSuccess: true},
		{
			name: "finish", phase: "finish", newEntries: 1, protection: "disabled", wantSuccess: true,
			wantPatch: []operation{
				{Op: "replace", Path: "/metadata/labels/kustomize.toolkit.fluxcd.io~1name", Value: "infrastructure-operations"},
				{Op: "remove", Path: "/metadata/annotations/kustomize.toolkit.fluxcd.io~1prune"},
			},
		},
		{name: "stale source inventory", phase: "protect", oldEntries: 1, stale: true},
		{name: "old inventory still owns it", phase: "finish", oldEntries: 1, newEntries: 1, protection: "disabled"},
		{name: "missing protection", phase: "finish", newEntries: 1},
		{name: "reject full secret", phase: "protect", oldEntries: 1, fullSecret: true},
		{
			name: "reject replacement", phase: "protect", oldEntries: 1, changedUID: true,
			wantPatch: []operation{{Op: "add", Path: "/metadata/annotations/kustomize.toolkit.fluxcd.io~1prune", Value: "disabled"}},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			revision := "latest@sha256:" + strings.Repeat("a", 64)
			var patches []operation
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				var response string
				switch req.URL.Path {
				case sourcePath:
					if req.Method != http.MethodGet {
						t.Error("attempted to write to the Flux source")
					}
					response = fmt.Sprintf(`{"metadata":{"name":"flux-system","namespace":"flux-system","generation":2},
						"spec":{"url":"oci://ghcr.io/devantler-tech/platform/manifests","verify":{"provider":"cosign"}},
						"status":{"observedGeneration":2,"artifact":{"revision":%q},"conditions":[
						{"type":"Ready","status":"True","observedGeneration":2},{"type":"SourceVerified","status":"True","observedGeneration":2}]}}`, revision)
				case stagePath + previousOwner, stagePath + nextOwner:
					if req.Method != http.MethodGet {
						t.Error("attempted to write to a Flux inventory")
					}
					name := strings.TrimPrefix(req.URL.Path, stagePath)
					count := tc.oldEntries
					if name == nextOwner {
						count = tc.newEntries
					}
					stageRevision := revision
					if tc.stale {
						stageRevision = "latest@sha256:" + strings.Repeat("b", 64)
					}
					response = fmt.Sprintf(`{"metadata":{"name":%q,"namespace":"flux-system","generation":2},
						"spec":{"sourceRef":{"kind":"OCIRepository","name":"flux-system"}},
						"status":{"observedGeneration":2,"lastAppliedRevision":%q,"lastAttemptedRevision":%q,
						"conditions":[{"type":"Ready","status":"True","observedGeneration":2}],
						"inventory":{"entries":[{"id":"other","v":"v1"}%s]}}}`,
						name, stageRevision, stageRevision, strings.Repeat(fmt.Sprintf(`,{"id":%q,"v":"v1"}`, secretEntry), count))
				case secretPath:
					if req.Header.Get("Accept") != metadataAccept {
						t.Error("requested a full Secret")
					}
					if tc.fullSecret {
						response = `{"apiVersion":"v1","kind":"Secret","data":{"credentials":"ZmFrZQ=="}}`
						break
					}
					owner, prune, uid := previousOwner, tc.protection, "original-uid"
					if req.Method == http.MethodPatch {
						if req.Header.Get("Content-Type") != "application/json-patch+json" || json.NewDecoder(req.Body).Decode(&patches) != nil {
							t.Error("expected a conditional JSON Patch")
						}
						if tc.phase == "finish" {
							owner, prune = nextOwner, ""
						} else {
							prune = "disabled"
						}
						if tc.changedUID {
							uid = "replacement-uid"
						}
					} else if req.Method != http.MethodGet {
						t.Errorf("unexpected Secret method %s", req.Method)
					}
					annotations := `"kustomize.toolkit.fluxcd.io/ssa":"IfNotPresent"`
					if prune != "" {
						annotations += fmt.Sprintf(`,"kustomize.toolkit.fluxcd.io/prune":%q`, prune)
					}
					response = fmt.Sprintf(`{"apiVersion":"meta.k8s.io/v1","kind":"PartialObjectMetadata",
						"metadata":{"name":%q,"namespace":%q,"uid":%q,"resourceVersion":"42",
						"labels":{"kustomize.toolkit.fluxcd.io/name":%q,"kustomize.toolkit.fluxcd.io/namespace":"flux-system"},
						"annotations":{%s}}}`, secretName, secretNamespace, uid, owner, annotations)
				default:
					t.Errorf("unexpected request %s %s", req.Method, req.URL.Path)
					http.NotFound(w, req)
					return
				}
				if _, err := io.WriteString(w, response); err != nil {
					t.Errorf("write fixture response: %v", err)
				}
			}))
			defer server.Close()
			err := handoff(t.Context(), server.Client(), server.URL, tc.phase)
			if (err == nil) != tc.wantSuccess {
				t.Fatalf("handoff error = %v, want success %t", err, tc.wantSuccess)
			}
			var want []operation
			if len(tc.wantPatch) != 0 {
				want = append([]operation{
					{Op: "test", Path: "/metadata/uid", Value: "original-uid"},
					{Op: "test", Path: "/metadata/resourceVersion", Value: "42"},
				}, tc.wantPatch...)
			}
			if !reflect.DeepEqual(patches, want) {
				t.Errorf("metadata patch = %#v, want %#v", patches, want)
			}
		})
	}
}

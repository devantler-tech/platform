package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
)

func TestAbsentProviderMetadataRequiresOneRetainedUnusedBinding(t *testing.T) {
	tests := []struct {
		name   string
		change func(*absentProviderMetadataGraph)
		want   bool
	}{
		{name: "bound unused metadata", want: true},
		{name: "claim absent and PV released", want: true, change: func(g *absentProviderMetadataGraph) {
			g.claim = nil
			valueObject(g.pvs[0], "status")["phase"] = "Released"
		}},
		{name: "claim absent while PV still bound", change: func(g *absentProviderMetadataGraph) { g.claim = nil }},
		{name: "a workload consumes the claim", change: func(g *absentProviderMetadataGraph) {
			g.podSpecs = []object{{"volumes": []any{
				object{"persistentVolumeClaim": object{"claimName": "spire-data-spire-server-0"}},
			}}}
		}},
		{name: "an attachment exists even before it attaches", change: func(g *absentProviderMetadataGraph) {
			g.attachments = []object{{"spec": object{"source": object{"persistentVolumeName": "pvc-spire"}},
				"status": object{"attached": false}}}
		}},
		{name: "another PV aliases the provider handle", change: func(g *absentProviderMetadataGraph) {
			g.pvs = append(g.pvs, object{"metadata": object{"name": "other-pv"}, "spec": object{
				"csi": object{"driver": "csi.hetzner.cloud", "volumeHandle": "12345"},
			}})
		}},
		{name: "CSI could delete the backend", change: func(g *absentProviderMetadataGraph) {
			valueObject(g.pvs[0], "spec")["persistentVolumeReclaimPolicy"] = "Delete"
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fixture := spireOrphanTestGraph("4ee1fb7e-9981-44b7-8e11-8cb77f2ae852")
			g := absentProviderMetadataGraph{claim: fixture.claim, pvs: []object{fixture.pv}}
			if tt.change != nil {
				tt.change(&g)
			}
			binding, _, err := bindAbsentProviderMetadata(absentSPIREMetadata, g)
			if (err == nil) != tt.want || tt.want && (binding.Claim.UID == "" || binding.PV.Name != "pvc-spire") {
				t.Fatalf("unexpected metadata scope: %v", err)
			}
		})
	}
}

func TestAbsentProviderMetadataOnlyAuthorizesTheTwoFixedScopes(t *testing.T) {
	digest := strings.Repeat("a", 64)
	for _, tt := range []struct {
		name, operation, confirmation, ref, verifiedSource string
		want                                               bool
	}{
		{"fixed SPIRE reader", observeAbsentProviderOperation, observeAbsentProviderOperation + ":spire", "refs/heads/main", strings.Repeat("c", 40), true},
		{"reader without verified source", observeAbsentProviderOperation, observeAbsentProviderOperation + ":spire", "refs/heads/main", "", false},
		{"fixed OpenBao writer", retireAbsentProviderOperation, retireAbsentProviderOperation + ":openbao:" + digest, "refs/heads/main", "", true},
		{"writer cannot use the observer source", retireAbsentProviderOperation, retireAbsentProviderOperation + ":openbao:" + digest, "refs/heads/main", strings.Repeat("c", 40), false},
		{"unrelated archive", retireAbsentProviderOperation, retireAbsentProviderOperation + ":vault-snapshots-recovery:" + digest, "refs/heads/main", "", false},
		{"observer cannot retire", retireAbsentProviderOperation, observeAbsentProviderOperation + ":spire", "refs/heads/main", "", false},
		{"writer requires an exact digest", retireAbsentProviderOperation, retireAbsentProviderOperation + ":spire", "refs/heads/main", "", false},
		{"branch workflow cannot authenticate", observeAbsentProviderOperation, observeAbsentProviderOperation + ":spire", "refs/heads/feature", strings.Repeat("c", 40), false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			env := map[string]string{
				"LONGHORN_V2_OPERATION": tt.operation, "LONGHORN_V2_CONFIRM": tt.confirmation,
				"GITHUB_EVENT_NAME": "workflow_dispatch", "GITHUB_REF": tt.ref, "GITHUB_RUN_ATTEMPT": "1",
				"GITHUB_ACTIONS": "true", "GITHUB_REPOSITORY": "devantler-tech/platform", "RUNNER_ENVIRONMENT": "github-hosted",
				"GITHUB_WORKFLOW_REF": "devantler-tech/platform/.github/workflows/prepare-longhorn-v2-node.yaml@refs/heads/main",
				"GITHUB_SHA":          strings.Repeat("b", 40), "GITHUB_RUN_ID": "12345678901",
				absentProviderObservationSource: tt.verifiedSource,
			}
			_, got, err := authorizeAbsentProviderMetadata(func(key string) string { return env[key] }, tt.operation)
			if (err == nil) != tt.want || tt.want && tt.operation == retireAbsentProviderOperation && got != digest {
				t.Fatalf("unexpected fixed-scope confirmation: digest=%q, err=%v", got, err)
			}
		})
	}
}

func TestAbsentProviderMetadataRecordsAndRemovesOnlyItsOriginalResources(t *testing.T) {
	const uid = "4ee1fb7e-9981-44b7-8e11-8cb77f2ae852"
	const source = "0123456789abcdef0123456789abcdef01234567"
	const claimPath = "--raw=/api/v1/namespaces/kube-system/persistentvolumeclaims/" + spireOrphanClaim
	const pvPath = "--raw=/api/v1/persistentvolumes/pvc-spire"
	for _, tt := range []struct {
		name        string
		status      int
		addConsumer bool
		wantWrites  []string
	}{
		{name: "both retired through fixed native CAS requests", status: http.StatusNotFound,
			wantWrites: []string{"checkpoint", "claim dry-run", "claim delete", "PV dry-run", "PV delete"}},
		{name: "provider permission failure refuses all writes", status: http.StatusForbidden},
		{name: "new consumer refuses the actual delete", status: http.StatusNotFound, addConsumer: true,
			wantWrites: []string{"checkpoint", "claim dry-run"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			fixture := spireOrphanTestGraph(uid)
			var checkpoint object
			var writes []string
			consumer := false
			command := func(_ context.Context, payload []byte, program string, args ...string) ([]byte, error) {
				if program == "git" {
					return []byte(source + "\trefs/heads/main\n"), nil
				}
				if program != "kubectl" || len(args) < 4 || args[0] != "--context=admin@prod" {
					t.Fatal("unexpected command or context")
				}
				switch args[2] {
				case "create":
					if checkpoint != nil || args[3] != "--filename=/dev/stdin" || json.Unmarshal(payload, &checkpoint) != nil ||
						text(checkpoint, "metadata", "name") != "longhorn-v2-absent-provider-metadata-spire" || value(checkpoint, "immutable") != true {
						t.Fatal("only the fixed immutable lineage receipt may be created")
					}
					checkpointMeta := valueObject(checkpoint, "metadata")
					checkpointMeta["uid"], checkpointMeta["resourceVersion"] = "9ee1fb7e-9981-44b7-8e11-8cb77f2ae852", "26"
					writes = append(writes, "checkpoint")
					return json.Marshal(checkpoint)
				case "delete":
					var options object
					if checkpoint == nil || len(args) != 5 || args[4] != "--filename=/dev/stdin" ||
						json.Unmarshal(payload, &options) != nil || text(options, "propagationPolicy") != "Foreground" ||
						text(options, "preconditions", "resourceVersion") != "23" {
						t.Fatal("deletion requires an immutable checkpoint and exact CAS options")
					}
					dry := value(options, "dryRun") != nil
					switch args[3] {
					case claimPath:
						if fixture.claim == nil || text(options, "preconditions", "uid") != uid {
							t.Fatal("the request did not bind the exact old claim")
						}
						if dry {
							writes = append(writes, "claim dry-run")
							consumer = tt.addConsumer
						} else {
							writes = append(writes, "claim delete")
							fixture.claim = nil
							valueObject(fixture.pv, "status")["phase"] = "Released"
						}
					case pvPath:
						if fixture.claim != nil || text(fixture.pv, "status", "phase") != "Released" ||
							text(options, "preconditions", "uid") != text(fixture.pv, "metadata", "uid") {
							t.Fatal("the old retained PV must be released before its own exact CAS request")
						}
						if dry {
							writes = append(writes, "PV dry-run")
						} else {
							writes = append(writes, "PV delete")
							fixture.pv = nil
						}
					default:
						t.Fatal("unexpected deletion endpoint")
					}
					return []byte("{}"), nil
				case "get":
					switch args[3] {
					case "helmreleases.helm.toolkit.fluxcd.io":
						return json.Marshal(fixture.cilium)
					case "statefulset":
						return nil, nil
					case "configmap", "persistentvolumeclaim":
						result := checkpoint
						if args[3] == "persistentvolumeclaim" {
							result = fixture.claim
						}
						if result == nil {
							return nil, nil
						}
						return json.Marshal(result)
					case "persistentvolumes":
						if fixture.pv != nil {
							return json.Marshal(object{"items": []object{fixture.pv}})
						}
					case "pods":
						if consumer {
							return []byte(`{"items":[{"metadata":{"namespace":"kube-system"},"spec":{"volumes":[{"persistentVolumeClaim":{"claimName":"spire-data-spire-server-0"}}]}}]}`), nil
						}
					case "volumeattachments.storage.k8s.io", "statefulsets", "deployments", "daemonsets", "replicasets", "replicationcontrollers", "jobs", "cronjobs":
					default:
						return nil, errors.New("unexpected read")
					}
					return []byte(`{"items":[]}`), nil
				}
				return nil, errors.New("unexpected mutation")
			}
			transport := openBaoProviderTransport(func(req *http.Request) (*http.Response, error) {
				if req.Method != http.MethodGet || req.URL.String() != "https://api.hetzner.cloud/v1/volumes/12345" || req.Body != nil {
					t.Fatal("the provider may only read the selected missing handle")
				}
				return &http.Response{StatusCode: tt.status, Body: io.NopCloser(strings.NewReader(`{"error":{"code":"not_found"}}`))}, nil
			})
			c := client{run: command, context: "admin@prod"}
			binding, _, err := bindAbsentProviderMetadata(absentSPIREMetadata, absentProviderMetadataGraph{
				claim: fixture.claim, pvs: []object{fixture.pv},
			})
			if err != nil {
				t.Fatal(err)
			}
			scope := absentProviderMetadataDigest(absentSPIREMetadata, source, binding)
			err = retireAbsentProviderMetadata(t.Context(), c, transport, "fixture", source, "12345678901", absentSPIREMetadata, scope)
			wantSuccess := tt.status == http.StatusNotFound && !tt.addConsumer
			if (err == nil) != wantSuccess || !slices.Equal(writes, tt.wantWrites) {
				t.Fatalf("unexpected metadata retirement: err=%v, writes=%v", err, writes)
			}
		})
	}
}

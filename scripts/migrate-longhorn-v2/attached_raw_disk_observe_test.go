package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/devantler-tech/platform/internal/longhorninventory"
)

type attachedObservationReader struct {
	nativeReplicaReader
	t           *testing.T
	boot, final string
	reads       int
	changedDisk bool
}

func (r attachedObservationReader) BootID(context.Context) (string, error) {
	return r.final, nil
}

func (r *attachedObservationReader) ListAttachedDisk(_ context.Context, handle string, sources []string, minimum uint64) (longhorninventory.AttachedDiskReport, longhorninventory.AttachedDiskIdentity, error) {
	if handle != "121" || !slices.Equal(sources, []string{"120"}) || minimum != 160_000_000_000 {
		r.t.Fatal("native device read lost the provider identity, source exclusion or requested size")
	}
	r.reads++
	device := "/dev/vdf"
	if r.reads > 1 && r.changedDisk {
		device = "/dev/vdg"
	}
	return longhorninventory.AttachedDiskReport{SizeBytes: minimum, SectorSize: 512, Digest: strings.Repeat("a", 64)},
		longhorninventory.AttachedDiskIdentity{DevPath: device, BootID: r.boot}, nil
}

func TestAttachedDiskObservationBindsTheFinalNativeIdentity(t *testing.T) {
	const source = "acef1536f21e1b8cf32d62c6045fc989fa8e55d6"
	const boot = "b4a63013-08ed-4bbf-9954-760fd678ed3f"
	const machine = "f1b3a5cc-85f6-4f2c-9e90-0c8b3ab3d2c1"
	const address = "10.0.99.4"
	const token = "synthetic-provider-token"
	for _, trial := range []struct {
		name, finalBoot          string
		changedDisk, changedMain bool
		temporary, replacedNode  bool
	}{
		{name: "stable native identity", finalBoot: boot},
		{name: "stable activated temporary worker", finalBoot: boot, temporary: true},
		{name: "replacement node on the same temporary worker slot", finalBoot: boot, temporary: true, replacedNode: true},
		{name: "new native boot before Kubernetes catches up", finalBoot: "303f5144-509c-4caf-bb76-7f6d63ade82a"},
		{name: "same boot but changed native device", finalBoot: boot, changedDisk: true},
		{name: "same boot but changed device on temporary worker", finalBoot: boot, changedDisk: true, temporary: true},
		{name: "main advanced while reading the final native device", finalBoot: boot, changedMain: true},
	} {
		t.Run(trial.name, func(t *testing.T) {
			node := "prod-worker-1"
			const nodeUID = "b286e4f7-51db-4bc1-aa4d-65dd9cf592cb"
			metadata := object{"name": node, "uid": nodeUID, "resourceVersion": "10"}
			plan := attachedRawDiskPlan{VolumeID: 121, SizeGB: 160, Run: "123", Source: source}
			if trial.temporary {
				node = "autoscale-longhorn-v1-abcdef1234567890"
				metadata["name"] = node
				metadata["labels"] = object{migrationPoolLabel: "v1"}
				plan.Temporary = &temporaryV2Binding{
					Selection: "temporary-v1-1", Name: node, NodeUID: nodeUID, ProviderID: "hcloud://321",
					BootID: boot, MachineUUID: machine, LonghornUID: "0edc762c-3df0-406d-b2af-5c45b95adc1c",
					EphemeralUUID: "9b9ba97c-fea6-4272-a3fd-68b74423c0f1", RawPartitionUUID: "de9db5d7-d860-4f15-9c46-9e4f57855847",
					PreparationUID: "c3295d17-1287-4e90-844b-38d0124d1e34",
				}
			}
			nodeReads, providerReads, sourceReads, closes := 0, 0, 0, 0
			reader := &attachedObservationReader{t: t, boot: boot, final: trial.finalBoot, changedDisk: trial.changedDisk}
			c := client{context: "admin@prod", run: func(_ context.Context, input []byte, program string, args ...string) ([]byte, error) {
				if input != nil {
					t.Fatal("attached disk observation sent a mutation body")
				}
				switch {
				case program == "git" && slices.Equal(args, []string{"ls-remote", "--exit-code", "https://github.com/devantler-tech/platform.git", "refs/heads/main"}):
					if trial.changedMain && reader.reads == 2 {
						return []byte(strings.Repeat("d", 40) + "\trefs/heads/main\n"), nil
					}
					return []byte(source + "\trefs/heads/main\n"), nil
				case program == "gh" && slices.Equal(args, []string{"api", "repos/devantler-tech/platform/actions/runs/123/attempts/1"}):
					return json.Marshal(object{"id": 123, "status": "completed", "conclusion": "success",
						"head_branch": "main", "head_sha": source, "run_attempt": 1, "event": "workflow_dispatch",
						"path": ".github/workflows/prepare-longhorn-v2-node.yaml"})
				case program == "kubectl" && slices.Equal(args, []string{"--context=admin@prod", "--request-timeout=20s", "get", "node", node, "--output=json"}):
					nodeReads++
					if trial.replacedNode && nodeReads > 1 {
						metadata["uid"] = "51cb7c9f-b2d0-4296-84ff-e2475dc60ade"
					}
					return json.Marshal(object{"apiVersion": "v1", "kind": "Node",
						"metadata": metadata,
						"spec":     object{"providerID": "hcloud://321"},
						"status": object{"nodeInfo": object{"systemUUID": machine, "bootID": boot},
							"conditions": []object{{"type": "Ready", "status": "True"}},
							"addresses":  []object{{"type": "InternalIP", "address": address}}}})
				case program == "kubectl" && slices.Equal(args, []string{"--context=admin@prod", "--request-timeout=20s", "get", "--raw=/api/v1/persistentvolumes"}):
					sourceReads++
					return json.Marshal(object{"apiVersion": "v1", "kind": "PersistentVolumeList", "metadata": object{"resourceVersion": "20"},
						"items": []object{{"metadata": object{"name": "original", "uid": "7bce200b-9413-41bb-9baa-15e3331ed094", "resourceVersion": "15"},
							"spec": object{"csi": object{"driver": "csi.hetzner.cloud", "volumeHandle": "120"}}}}})
				case program == "talosctl" && slices.Equal(args, []string{"--nodes=" + address, "get", "systeminformation", "systeminformation", "--output=json"}):
					return json.Marshal(object{"metadata": object{"id": "systeminformation", "namespace": "hardware"}, "spec": object{"uuid": machine}})
				default:
					t.Fatalf("unexpected attached disk observation command: %s %v", program, args)
					return nil, nil
				}
			}}
			transport := openBaoProviderTransport(func(req *http.Request) (*http.Response, error) {
				if req.Method != http.MethodGet || req.URL.String() != "https://api.hetzner.cloud/v1/volumes/121" || req.Header.Get("Authorization") != "Bearer "+token {
					t.Fatal("unexpected provider request")
				}
				providerReads++
				raw := `{"volume":{"id":121,"assignee":{"id":321,"type":"server"},"size":160,"status":"available","linux_device":"/dev/disk/by-id/scsi-0HC_Volume_121","labels":{"longhorn-v2-attachment-run":"123","longhorn-v2-attachment-source":"` + source + `"}}}`
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(raw))}, nil
			})
			factory := func(_ context.Context, actual string) (nativeReplicaReader, func() error, error) {
				if actual != address {
					t.Fatal("native reader selected a different worker")
				}
				return reader, func() error {
					closes++
					return nil
				}, nil
			}
			report, err := observeOwnedAttachedRawDisk(t.Context(), c, factory, transport, token, source, node, plan)
			if trial.replacedNode {
				if err == nil || report != (longhorninventory.AttachedDiskReport{}) ||
					nodeReads != 2 || providerReads != 1 || sourceReads != 1 || reader.reads != 1 || closes != 1 {
					t.Fatal("a replaced temporary worker reached a second provider read or returned a disk witness")
				}
				return
			}
			if nodeReads != 2 || providerReads != 2 || sourceReads != 2 || closes != 1 {
				t.Fatalf("incomplete native read bracket: node=%d provider=%d sources=%d closes=%d, error=%v", nodeReads, providerReads, sourceReads, closes, err)
			}
			if trial.finalBoot == boot && !trial.changedDisk && !trial.changedMain {
				if err != nil || report.SizeBytes != 160_000_000_000 {
					t.Fatalf("stable provider and native witnesses failed: %v", err)
				}
			} else if err == nil || report != (longhorninventory.AttachedDiskReport{}) {
				t.Fatal("a changed source, native disk or boot returned an attached disk witness")
			}
		})
	}
}

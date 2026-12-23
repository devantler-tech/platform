package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/devantler-tech/platform/internal/longhorninventory"
)

type unusedPreparationFixture struct {
	base                        *preparationAPI
	baseline                    object
	nativeCalls                 int
	layoutWrites                int
	layoutInstalled             bool
	layoutWriteUncertain        bool
	badNativeAfter              int
	missingBaseline, noRecovery bool
	afterReset                  func()
	dropPinWrites               bool
	preStaged                   bool
	preStagedEphemeralSizing    bool
}

func TestUnusedStagingPreparationRequiresTheLargerNativeLayout(t *testing.T) {
	f, p := unusedPreparationAPI(t)
	p.staging = true
	if err := p.prepare(context.Background()); err != nil {
		t.Fatal(err)
	}
	if f.layoutWrites != 1 || f.base.resets != 1 || p.j.Phase != "prepared" ||
		p.j.PreparedRawUUID != "12345678-1234-4234-8234-000000000078" {
		t.Fatal("larger capacity did not use one verified layout change and one guarded reset")
	}
	if err := p.prepare(context.Background()); err != nil || f.layoutWrites != 1 || f.base.resets != 1 {
		t.Fatal("completed staging preparation repeated a mutation", err)
	}
	p.c.run = func(ctx context.Context, input []byte, program string, args ...string) ([]byte, error) {
		data, err := f.run(ctx, input, program, args...)
		if err != nil || program != "talosctl" || len(args) != 5 || args[2] != "volumestatus" || args[3] != "r-longhorn" {
			return data, err
		}
		var changed object
		if err = json.Unmarshal(data, &changed); err != nil {
			t.Fatal(err)
		}
		valueObject(changed, "spec")["partitionUUID"] = "12345678-1234-4234-8234-000000000079"
		return json.Marshal(changed)
	}
	if _, err := p.unusedPostState(t.Context()); err == nil || f.base.resets != 1 {
		t.Fatal("staging readback accepted a replacement after binding the prepared partition")
	}
}

func TestUnusedStagingRecoveryRestoresConfigurationWithoutReset(t *testing.T) {
	f, p := unusedPreparationAPI(t)
	p.staging = true
	interruptTemporaryReset(t, f, &p)
	// A routine deployment has reinstalled the standard config. The larger
	// native partition remains in place and must not be provisioned again.
	f.layoutInstalled = false
	if _, err := p.unusedPostState(t.Context()); err != replacedStagingLayout || f.layoutWrites != 1 {
		t.Fatalf("read-only recovery did not identify the rollback without writing: %v, writes=%d", err, f.layoutWrites)
	}
	if err := p.prepare(t.Context()); err != nil || p.j.Phase != "prepared" || f.layoutWrites != 2 || f.base.resets != 1 {
		t.Fatalf("protected recovery did not restore and release: %v, phase=%s writes=%d resets=%d", err, p.j.Phase, f.layoutWrites, f.base.resets)
	}
	if err := p.prepare(t.Context()); err != nil || f.layoutWrites != 2 || f.base.resets != 1 {
		t.Fatalf("completed recovery repeated a host change: %v", err)
	}
}

func TestUnusedStagingRecoveryHoldsOnUnprovenInputs(t *testing.T) {
	for _, mode := range []string{"unreadable config", "different layout", "wrong raw geometry", "foreign fence", "unowned pin", "resident engine", "stale source"} {
		t.Run(mode, func(t *testing.T) {
			f, p := unusedPreparationAPI(t)
			p.staging = true
			interruptTemporaryReset(t, f, &p)
			f.layoutInstalled = false
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			checked := false
			p.c.run = func(ctx context.Context, input []byte, program string, args ...string) ([]byte, error) {
				data, err := f.run(ctx, input, program, args...)
				if program != "talosctl" || len(args) != 5 || args[1] != "get" {
					return data, err
				}
				if args[2] == "volumestatus" && args[3] == "r-longhorn" && mode == "wrong raw geometry" {
					checked = true
					defer cancel()
					var volume object
					if json.Unmarshal(data, &volume) != nil {
						t.Fatal("malformed fixture volume")
					}
					valueObject(volume, "spec")["size"] = float64(96 << 30)
					return json.Marshal(volume)
				}
				if args[2] == "volumeconfig" && args[3] == "r-longhorn" {
					checked = true
					switch mode {
					case "unreadable config":
						defer cancel()
						return nil, errors.New("private read error")
					case "different layout":
						defer cancel()
						raw, _ := desiredConfigFixture()
						valueObject(raw, "spec", "provisioning", "partitionSpec")["maxSize"] = float64(120 << 30)
						return json.Marshal(raw)
					case "foreign fence":
						valueObject(f.base.node, "metadata", "annotations")[fenceAnnotation] = "foreign"
					case "unowned pin":
						delete(valueObject(f.base.node, "metadata", "annotations"), scaleDownDisabled)
					case "resident engine":
						f.base.s.engines[0]["spec"].(object)["nodeID"] = p.target
					case "stale source":
						f.base.staleSource = true
					}
				}
				return data, err
			}
			if err := p.prepare(ctx); err == nil || !checked || f.layoutWrites != 1 || f.base.resets != 1 || p.j.Phase != "reset-requested" || value(f.base.node, "spec", "unschedulable") != true {
				t.Fatalf("unproven recovery changed the held host: %v, checked=%v, phase=%s writes=%d resets=%d", err, checked, p.j.Phase, f.layoutWrites, f.base.resets)
			}
		})
	}
}

func interruptTemporaryReset(t *testing.T, f *unusedPreparationFixture, p *temporaryPreparation) {
	t.Helper()
	initial, cancel := context.WithCancel(t.Context())
	defer cancel()
	f.afterReset = cancel
	if err := p.prepare(initial); !errors.Is(err, context.Canceled) || !f.base.postReset || f.base.resets != 1 || p.j.Phase != "reset-requested" {
		t.Fatalf("need the interrupted, journaled reset: phase=%s resets=%d err=%v", p.j.Phase, f.base.resets, err)
	}
}

func TestResetRecoveryReportsTheLastSafeReadinessGate(t *testing.T) {
	f, p := unusedPreparationAPI(t)
	p.staging = true
	initial, cancelInitial := context.WithCancel(t.Context())
	defer cancelInitial()
	f.afterReset = cancelInitial
	if err := p.prepare(initial); !errors.Is(err, context.Canceled) || f.base.resets != 1 || p.j.Phase != "reset-requested" {
		t.Fatalf("need the interrupted, journaled reset: phase=%s resets=%d err=%v", p.j.Phase, f.base.resets, err)
	}

	recovery, cancelRecovery := context.WithCancel(t.Context())
	defer cancelRecovery()
	const privateDiagnostic = "private native command details"
	witnessed := false
	p.c.run = func(ctx context.Context, input []byte, program string, args ...string) ([]byte, error) {
		if program == "talosctl" && len(args) == 5 && args[2] == "volumestatus" && args[3] == "r-longhorn" {
			witnessed = true
			cancelRecovery()
			return nil, errors.New(privateDiagnostic)
		}
		return f.run(ctx, input, program, args...)
	}
	err := p.prepare(recovery)
	if !witnessed || !errors.Is(err, context.Canceled) ||
		!strings.Contains(err.Error(), "temporary recovery waiting for readable raw volume status") ||
		strings.Contains(err.Error(), privateDiagnostic) {
		t.Fatalf("interrupted recovery did not report its safe failed gate: %v", err)
	}
	if f.base.resets != 1 || p.j.Phase != "reset-requested" || value(f.base.node, "spec", "unschedulable") != true {
		t.Fatalf("recovery gate failure mutated its worker: phase=%s resets=%d", p.j.Phase, f.base.resets)
	}
}

func TestResetRecoveryUsesMatchingNativeEphemeralIdentityWhenStatusOmitsUUID(t *testing.T) {
	const originalUUID = "12345678-1234-4234-8234-000000000047"
	for _, mode := range []string{"new", "original", "wrong partition", "missing"} {
		t.Run(mode, func(t *testing.T) {
			f, p := unusedPreparationAPI(t)
			p.staging = true
			p.c.run = func(ctx context.Context, input []byte, program string, args ...string) ([]byte, error) {
				data, err := f.run(ctx, input, program, args...)
				if err != nil || program != "talosctl" || len(args) != 5 ||
					args[2] != "volumestatus" || args[3] != "EPHEMERAL" {
					return data, err
				}
				var volume object
				if err := json.Unmarshal(data, &volume); err != nil {
					t.Fatal(err)
				}
				spec := valueObject(volume, "spec")
				if !f.base.postReset {
					spec["uuid"] = originalUUID
					return json.Marshal(volume)
				}
				delete(spec, "uuid")
				spec["partitionUUID"] = "12345678-1234-4234-8234-000000000045"
				return json.Marshal(volume)
			}
			open := p.reader
			p.reader = func(ctx context.Context, address string) (nativeReplicaReader, func() error, error) {
				reader, closeReader, err := open(ctx, address)
				if err != nil || !f.base.postReset {
					return reader, closeReader, err
				}
				return rebuiltEphemeralReaderFixture{nativeReplicaReader: reader, mode: mode, originalUUID: originalUUID}, closeReader, nil
			}
			// Interrupt at the recorded reset rather than racing the runner's
			// scheduler through the pre-reset inventory observations.
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			f.afterReset = cancel
			if err := p.prepare(ctx); !errors.Is(err, context.Canceled) || p.j.Phase != "reset-requested" ||
				f.base.resets != 1 || value(f.base.node, "spec", "unschedulable") != true {
				t.Fatalf("reset interruption did not preserve the owned fence: phase=%s resets=%d err=%v", p.j.Phase, f.base.resets, err)
			}
			if mode == "new" {
				err := p.prepare(t.Context())
				if err != nil || p.j.Phase != "prepared" || f.base.resets != 1 {
					t.Fatalf("native recovery did not release the worker: phase=%s resets=%d err=%v", p.j.Phase, f.base.resets, err)
				}
				return
			}
			_, err := p.unusedPostState(t.Context())
			if err == nil || p.j.Phase != "reset-requested" || f.base.resets != 1 ||
				value(f.base.node, "spec", "unschedulable") != true {
				t.Fatalf("unproven recovery was accepted: phase=%s resets=%d err=%v", p.j.Phase, f.base.resets, err)
			}
		})
	}
}

type rebuiltEphemeralReaderFixture struct {
	nativeReplicaReader
	mode, originalUUID string
}

func (r rebuiltEphemeralReaderFixture) RebuiltEphemeralUUID(_ context.Context, partitionUUID string) (string, error) {
	if partitionUUID != "12345678-1234-4234-8234-000000000045" || r.mode == "wrong partition" {
		return "", errors.New("native partition mismatch")
	}
	switch r.mode {
	case "new":
		return "12345678-1234-4234-8234-000000000046", nil
	case "original":
		return r.originalUUID, nil
	default:
		return "", nil
	}
}

func TestUncertainStagingConfigurationRequiresNativeReadbackBeforeReset(t *testing.T) {
	f, p := unusedPreparationAPI(t)
	p.staging, f.layoutWriteUncertain = true, true
	if err := p.prepare(context.Background()); err == nil || f.layoutWrites != 1 || f.base.resets != 0 || p.j.Phase != "draining" {
		t.Fatal("an uncertain staging change authorized a reset", err)
	}
	if err := p.prepare(context.Background()); err != nil || f.layoutWrites != 1 || f.base.resets != 1 || p.j.Phase != "prepared" {
		t.Fatal("native staging readback did not recover the guarded reset", err)
	}
}

func TestStagingRejectsInsufficientNativePartitionSizeBeforeMutation(t *testing.T) {
	f, p := unusedPreparationAPI(t)
	p.staging = true
	p.reader = func(context.Context, string) (nativeReplicaReader, func() error, error) {
		r := &unusedParentReaderFixture{
			temporaryNativeReader: temporaryNativeReader{boot: text(f.base.node, "status", "nodeInfo", "bootID")},
			ephemeralSize:         190 << 30,
		}
		return r, func() error { return nil }, nil
	}
	if err := p.prepare(context.Background()); err == nil || f.base.cm != nil || f.layoutWrites != 0 || f.base.resets != 0 {
		t.Fatal("smaller native partition allowed a staging change", err)
	}
}

// preStagedPreparationAPI models a replacement member that its pool created
// with the staging layout: the configuration already reserves the 144 GiB raw
// volume, which Talos provisioned at first boot beside a smaller EPHEMERAL.
func preStagedPreparationAPI(t *testing.T, rawSize uint64) (*unusedPreparationFixture, temporaryPreparation) {
	t.Helper()
	f, p := unusedPreparationAPI(t)
	p.staging, p.preStaged = true, true
	f.layoutInstalled, f.preStaged = true, true
	p.reader = func(_ context.Context, address string) (nativeReplicaReader, func() error, error) {
		f.nativeCalls++
		if address != "10.0.99.7" {
			t.Fatal("temporary inspection selected another endpoint")
		}
		return &unusedParentReaderFixture{
			temporaryNativeReader: temporaryNativeReader{boot: text(f.base.node, "status", "nodeInfo", "bootID")},
			mode:                  "cache directories only", ephemeralSize: 146 << 30, rawSize: rawSize,
		}, func() error { return nil }, nil
	}
	return f, p
}

func TestPreStagedReplacementKeepsItsRawVolumeThroughOneEphemeralReset(t *testing.T) {
	for _, tc := range []struct {
		name              string
		hasFixedMax       bool
		losePatchResponse bool
		wantPatches       int
	}{
		{name: "relative size is normalized before reset", wantPatches: 1},
		{name: "fixed size needs no patch", hasFixedMax: true},
		{name: "a lost patch response is read back before reset", losePatchResponse: true, wantPatches: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, p := preStagedPreparationAPI(t, 144<<30)
			f.preStagedEphemeralSizing = tc.hasFixedMax
			if tc.losePatchResponse {
				f.layoutWriteUncertain = true
				if err := p.prepare(t.Context()); err == nil || f.layoutWrites != 1 || f.base.resets != 0 || p.j.Phase != "draining" {
					t.Fatal("an uncertain sizing patch allowed reset without readback", err)
				}
			}
			if err := p.prepare(t.Context()); err != nil {
				t.Fatal(err)
			}
			if f.layoutWrites != tc.wantPatches || f.base.resets != 1 || p.j.Phase != "prepared" || !p.j.StagingLayout || !p.j.FixedStagingEphemeral ||
				p.j.PreparedRawUUID != "12345678-1234-4234-8234-000000000078" {
				t.Fatal("a pre-staged replacement did not preserve its raw disk through the guarded reset")
			}
			if err := p.prepare(t.Context()); err != nil || f.layoutWrites != tc.wantPatches || f.base.resets != 1 {
				t.Fatal("completed pre-staged preparation repeated a mutation", err)
			}
		})
	}
}

func TestPreStagedResetRecoveryReappliesTheBoundFixedProfile(t *testing.T) {
	f, p := preStagedPreparationAPI(t, 144<<30)
	interruptTemporaryReset(t, f, &p)
	if !p.j.FixedStagingEphemeral {
		t.Fatal("reset intent did not retain the fixed layout recovery profile")
	}
	f.layoutInstalled = false
	f.preStagedEphemeralSizing = false
	if _, err := p.unusedPostState(t.Context()); err != replacedStagingLayout || f.layoutWrites != 1 {
		t.Fatalf("read-only recovery did not recognize the known rollback: %v", err)
	}
	if err := p.prepare(t.Context()); err != nil {
		t.Fatal(err)
	}
	if p.j.Phase != "prepared" || !p.j.FixedStagingEphemeral || !f.preStagedEphemeralSizing || f.layoutWrites != 2 || f.base.resets != 1 {
		t.Fatal("recovery failed to restore the fixed layout without repeating the reset")
	}
}

func TestPreStagedLayoutIsRefusedBeforeAnyWriteWithoutItsEvidence(t *testing.T) {
	for _, tc := range []struct {
		name    string
		arrange func(*unusedPreparationFixture, *temporaryPreparation)
	}{
		{"ordinary staging preparation", func(_ *unusedPreparationFixture, p *temporaryPreparation) { p.preStaged = false }},
		{"raw volume at another size", func(f *unusedPreparationFixture, _ *temporaryPreparation) { f.preStaged = false }},
		{"native raw volume not provisioned", func(f *unusedPreparationFixture, p *temporaryPreparation) {
			p.reader = func(context.Context, string) (nativeReplicaReader, func() error, error) {
				f.nativeCalls++
				return &unusedParentReaderFixture{
					temporaryNativeReader: temporaryNativeReader{boot: text(f.base.node, "status", "nodeInfo", "bootID")},
					mode:                  "cache directories only", ephemeralSize: 146 << 30,
				}, func() error { return nil }, nil
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, p := preStagedPreparationAPI(t, 144<<30)
			tc.arrange(f, &p)
			if err := p.prepare(context.Background()); err == nil || f.base.cm != nil || f.layoutWrites != 0 || f.base.resets != 0 ||
				value(f.base.node, "spec", "unschedulable") == true {
				t.Fatal("an unproven pre-staged layout reached a journal, cordon or reset", err)
			}
		})
	}
}

func TestStagingHoldsIfMainMovesAtEitherMutationBoundary(t *testing.T) {
	for _, phase := range []string{"layout apply", "reset request"} {
		t.Run(phase, func(t *testing.T) {
			f, p := unusedPreparationAPI(t)
			p.staging = true
			oldLayoutRead := false
			p.c.run = func(ctx context.Context, input []byte, program string, args ...string) ([]byte, error) {
				if phase == "layout apply" && program == "talosctl" && len(args) == 5 && args[1] == "get" {
					if args[2] == "volumeconfig" && args[3] == "EPHEMERAL" && f.nativeCalls == 2 {
						oldLayoutRead = true
					}
					if args[2] == "systeminformation" && oldLayoutRead {
						f.base.staleSource = true
					}
				}
				response, err := f.run(ctx, input, program, args...)
				if phase == "reset request" && program == "kubectl" && len(args) > 3 && args[2] == "patch" && args[3] == "configmap" {
					var j journal
					if json.Unmarshal([]byte(text(f.base.cm, "data", "record")), &j) == nil && j.Phase == "reset-requested" {
						f.base.staleSource = true
					}
				}
				return response, err
			}
			err := p.prepare(context.Background())
			if err == nil || !f.base.staleSource || f.base.resets != 0 || phase == "layout apply" && f.layoutWrites != 0 {
				t.Fatal("moved main allowed a forward storage mutation", err)
			}
		})
	}
}

func unusedBaselineFixture(t *testing.T, s inventory) object {
	t.Helper()
	machines, err := benchmarkMachines(s, "v1")
	if err != nil {
		t.Fatal(err)
	}
	metrics, err := parseFIO(fioFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	record := benchmarkRecord{Version: 2, Phase: "v1", Source: strings.Repeat("1", 40), Run: "5678", Image: fioImage, Workload: benchmarkWorkload(), Namespace: "longhorn-benchmark-v1-5678", NamespaceUID: "scratch-uid", Machines: machines, Measurements: metrics, Cleaned: true, CompletedAt: "2026-10-29T18:00:00Z"}
	compute, managers, probe := benchmarkComputeFixture()
	record.CPU, err = benchmarkCompute(compute, managers, probe, "v1")
	if err != nil {
		t.Fatal(err)
	}
	record.Resources = map[string]benchmarkResource{
		"Namespace": {Name: record.Namespace, UID: "scratch-uid"}, "Pod": {Name: "fio", Namespace: record.Namespace, UID: "pod"},
		"NetworkPolicy": {Name: "fio-default-deny", Namespace: record.Namespace, UID: "policy"}, "PersistentVolumeClaim": {Name: "fio-data", Namespace: record.Namespace, UID: "claim"},
		"StorageClass": {Name: "lh-benchmark-v1-5678", UID: "class"}, "PersistentVolume": {Name: "scratch-pv", UID: "pv"}, "LonghornVolume": {Name: "scratch-volume", Namespace: "longhorn-system", UID: "volume"},
	}
	encoded, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	cm := resource("longhorn-v2-benchmark-v1")
	cm["data"] = object{"record": string(encoded)}
	return cm
}

func unusedPreparationAPI(t *testing.T) (*unusedPreparationFixture, temporaryPreparation) {
	t.Helper()
	base, old := newPreparationAPI(t, "evacuating")
	base.s = benchmarkInventoryFixture()
	base.s.nodes = append(base.s.nodes, capacityFixture()[3:]...)
	for i, n := range base.s.nodes {
		n["metadata"].(object)["uid"] = "uid-" + text(n, "metadata", "name")
		if value(n, "metadata", "annotations") == nil {
			n["metadata"].(object)["annotations"] = object{}
		}
		if value(n, "spec") == nil {
			n["spec"] = object{}
		}
		n["spec"].(object)["providerID"] = fmt.Sprintf("hcloud://%d", 500+i)
		n["status"].(object)["nodeInfo"] = object{"systemUUID": "hardware-" + text(n, "metadata", "name"), "bootID": fmt.Sprintf("12345678-1234-4234-8234-%012x", i+1), "osImage": "Talos fixture", "architecture": "amd64"}
		n["status"].(object)["addresses"] = []any{object{"type": "InternalIP", "address": fmt.Sprintf("10.0.99.%d", 4+i)}}
		if i >= 3 && i < 6 {
			delete(n["metadata"].(object)["annotations"].(object), scaleDownDisabled)
			delete(n["metadata"].(object)["annotations"].(object), capacityOwnerAnnotation)
			lh := resource(text(n, "metadata", "name"))
			lh["spec"] = object{"allowScheduling": false, "evictionRequested": true, "disks": object{}}
			lh["status"] = object{"diskStatus": object{}}
			base.s.storageNodes = append(base.s.storageNodes, lh)
		}
	}
	base.node, base.storage, base.cm = base.s.nodes[3], base.s.storageNodes[3], nil
	base.v2Off = true
	f := &unusedPreparationFixture{base: base}
	f.baseline = unusedBaselineFixture(t, base.s)
	p := temporaryPreparation{preparation: preparation{target: text(base.node, "metadata", "name"), name: "longhorn-v2-prepare-temporary-v1-1", temporarySelection: "temporary-v1-1", source: old.source, owner: old.owner, pools: old.pools}}
	p.c = client{context: "admin@prod", run: f.run, inventoryPools: old.pools}
	p.reader = func(_ context.Context, address string) (nativeReplicaReader, func() error, error) {
		f.nativeCalls++
		if address != "10.0.99.7" {
			t.Fatal("temporary inspection selected another endpoint")
		}
		mode := "cache directories only"
		if f.badNativeAfter > 0 && f.nativeCalls >= f.badNativeAfter {
			mode = "foreign directory"
		}
		return &unusedParentReaderFixture{temporaryNativeReader: temporaryNativeReader{boot: text(base.node, "status", "nodeInfo", "bootID")}, mode: mode}, func() error { return nil }, nil
	}
	return f, p
}

func (f *unusedPreparationFixture) run(ctx context.Context, input []byte, program string, args ...string) ([]byte, error) {
	f.base.t.Helper()
	if program == "gh" {
		return json.Marshal(object{"status": "completed", "head_sha": strings.Repeat("1", 40), "head_branch": "main", "event": "workflow_dispatch", "run_attempt": 1, "path": ".github/workflows/prepare-longhorn-v2-node.yaml"})
	}
	if program == "kubectl" && len(args) > 3 {
		if args[2] == "get" && strings.HasPrefix(args[3], "--raw=") {
			api, kind := "v1", "NodeList"
			var items []object
			switch args[3] {
			case "--raw=" + inventoryKubeNodes:
				items = f.base.s.nodes
			case "--raw=" + inventoryStorageNodes:
				api = "longhorn.io/v1beta2"
				items = f.base.s.storageNodes
			case "--raw=" + inventoryReplicas:
				api, kind = "longhorn.io/v1beta2", "ReplicaList"
				items = f.base.s.replicas
			default:
				f.base.t.Fatal("unexpected raw request")
			}
			return json.Marshal(object{"apiVersion": api, "kind": kind, "metadata": object{"resourceVersion": "1"}, "items": items})
		}
		if len(args) > 4 && args[2] == "get" && args[3] == "configmap" && args[4] == "longhorn-v2-benchmark-v1" {
			if f.missingBaseline {
				return nil, nil
			}
			return json.Marshal(f.baseline)
		}
		if len(args) > 4 && (args[2] == "get" || args[2] == "patch") && args[3] == "node" {
			if args[2] == "patch" && f.dropPinWrites {
				var patch []object
				if json.Unmarshal(input, &patch) != nil {
					f.base.t.Fatal("malformed test patch")
				}
				for _, change := range patch {
					if text(change, "path") == "/metadata/annotations" && text(valueObject(change, "value"), capacityOwnerAnnotation) == capacityOwnerValue {
						return nil, nil
					}
				}
			}
			for _, node := range f.base.s.nodes {
				if text(node, "metadata", "name") == args[4] {
					original := f.base.node
					f.base.node = node
					defer func() { f.base.node = original }()
					return f.base.run(ctx, input, program, args...)
				}
			}
			f.base.t.Fatal("unknown node request")
		}
	}
	if program == "talosctl" && len(args) > 1 && args[1] == "patch" {
		patch := stagingLayoutPatch
		if f.preStaged {
			patch = preStagedEphemeralPatch
			if f.base.postReset {
				_, raw, found := strings.Cut(stagingLayoutPatch, "\n---\n")
				if !found {
					f.base.t.Fatal("fixture staging layout missing raw volume")
				}
				patch += "---\n" + raw
			}
			f.preStagedEphemeralSizing = true
		}
		want := []string{"--nodes=10.0.99.7", "patch", "machineconfig", "--mode=no-reboot", "--patch=" + patch}
		var j journal
		if !reflect.DeepEqual(args, want) || json.Unmarshal([]byte(text(f.base.cm, "data", "record")), &j) != nil ||
			!j.StagingLayout || j.FixedStagingEphemeral != f.preStaged ||
			(j.Phase != "draining" && (j.Phase != "reset-requested" || !f.base.postReset)) || f.nativeCalls < 2 ||
			value(f.base.node, "spec", "unschedulable") != true {
			f.base.t.Fatal("staging patch lacked the exact target, journal, cordon and fresh native proof")
		}
		f.layoutWrites++
		f.layoutInstalled = true
		if f.layoutWriteUncertain {
			return nil, errors.New("staging configuration accepted but response lost")
		}
		return nil, nil
	}
	if f.layoutInstalled && program == "talosctl" && len(args) == 5 && args[2] == "volumeconfig" {
		raw, ephemeral := desiredConfigFixture()
		rawPartition := valueObject(raw, "spec", "provisioning", "partitionSpec")
		rawPartition["minSize"], rawPartition["maxSize"] = float64(144<<30), float64(144<<30)
		ephemeralPartition := valueObject(ephemeral, "spec", "provisioning", "partitionSpec")
		ephemeralPartition["maxSize"] = float64(152 << 30)
		if f.preStagedEphemeralSizing {
			ephemeralPartition["maxSize"] = float64(149 << 30)
			delete(ephemeralPartition, "negativeMaxSize")
		}
		if args[3] == "EPHEMERAL" {
			return json.Marshal(ephemeral)
		}
		return json.Marshal(raw)
	}
	if program == "talosctl" && len(args) > 1 && args[1] == "reset" {
		want := []string{"--nodes=10.0.99.7", "reset", "--system-labels-to-wipe=EPHEMERAL", "--reboot", "--graceful=true", "--wait", "--timeout=15m"}
		var j journal
		if !reflect.DeepEqual(args, want) || json.Unmarshal([]byte(text(f.base.cm, "data", "record")), &j) != nil || j.Schema != 2 || j.Phase != "reset-requested" ||
			f.nativeCalls < 3 || (f.preStaged && !f.preStagedEphemeralSizing) {
			f.base.t.Fatal("reset lacked its separate journal, fresh physical proof or exact EPHEMERAL scope")
		}
		f.base.resets++
		if !f.noRecovery {
			f.base.postReset = true
			f.base.node["status"].(object)["nodeInfo"].(object)["bootID"] = "12345678-1234-4234-8234-000000000099"
		}
		if f.afterReset != nil {
			f.afterReset()
		}
		if f.base.resetError {
			return nil, errors.New("accepted, response lost")
		}
		return nil, nil
	}
	data, err := f.base.run(ctx, input, program, args...)
	if err == nil && (f.base.postReset || f.preStaged) && program == "talosctl" && len(args) == 5 && args[2] == "volumestatus" &&
		(args[3] == "EPHEMERAL" || (f.layoutWrites > 0 || f.preStaged) && args[3] == "r-longhorn") {
		var volume object
		if json.Unmarshal(data, &volume) != nil {
			f.base.t.Fatal("malformed fixture volume")
		}
		size := float64(128 << 30)
		if args[3] == "r-longhorn" {
			size = float64(144 << 30)
		}
		volume["spec"].(object)["size"] = size
		return json.Marshal(volume)
	}
	return data, err
}

func TestUnusedTemporaryPreparationPreservesV1AndLeavesRawStorageFenced(t *testing.T) {
	f, p := unusedPreparationAPI(t)
	before, _ := json.Marshal(f.base.s.storageNodes[:3])
	if err := p.prepare(context.Background()); err != nil {
		t.Fatalf("empty temporary worker could not be prepared: %v (phase=%s native=%d resets=%d snapshots=%d)", err, p.j.Phase, f.nativeCalls, f.base.resets, f.base.snapshots)
	}
	after, _ := json.Marshal(f.base.s.storageNodes[:3])
	if f.base.resets != 1 || p.j.Phase != "prepared" || !reflect.DeepEqual(before, after) || value(f.base.storage, "spec", "allowScheduling") != false || value(f.base.storage, "spec", "evictionRequested") != true || len(valueObject(f.base.storage, "spec", "disks")) != 0 || value(f.base.node, "spec", "unschedulable") == true || text(f.base.node, "metadata", "annotations", fenceAnnotation) != "" {
		t.Fatal("temporary preparation changed V1 storage, enabled raw storage, or failed to recover its node")
	}
	if err := p.prepare(context.Background()); err != nil || f.base.resets != 1 {
		t.Fatal("prepared recovery replayed a reset:", err)
	}
}

type unusedParentReaderFixture struct {
	temporaryNativeReader
	rootCalls     int
	mode          string
	ephemeralSize uint64
	rawSize       uint64
	// rebuilt answers the native LUKS identity read; nil refuses it.
	rebuilt func(partitionUUID string) (string, error)
}

func (r *unusedParentReaderFixture) RebuiltEphemeralUUID(_ context.Context, partitionUUID string) (string, error) {
	if r.rebuilt == nil {
		return "", errors.New("no native EPHEMERAL identity read was expected")
	}
	return r.rebuilt(partitionUUID)
}

func (*unusedParentReaderFixture) ListReplicas(context.Context) (longhorninventory.Listing, error) {
	return longhorninventory.Listing{}, errors.New("missing replica path is not an emptiness proof")
}

func (r *unusedParentReaderFixture) ListStorageRoot(context.Context) (longhorninventory.Listing, error) {
	r.rootCalls++
	entries := []longhorninventory.Entry{{Name: ".", Mode: uint32(os.ModeDir), IsDir: true}}
	for _, name := range []string{"engine-binaries", "metadata", "logs", "unix-domain-socket"} {
		entries = append(entries, longhorninventory.Entry{Name: name, Mode: uint32(os.ModeDir), IsDir: true})
	}
	switch r.mode {
	case "replicas", "backing-images", "foreign directory":
		entries = append(entries, longhorninventory.Entry{Name: r.mode, Mode: uint32(os.ModeDir), IsDir: true})
	case "file":
		entries = append(entries, longhorninventory.Entry{Name: "unexpected", Mode: 0o600})
	case "instance manager state":
		entries = append(entries, longhorninventory.Entry{Name: "instance-manager", Mode: uint32(os.ModeDir), IsDir: true})
	case "instance manager file":
		entries = append(entries, longhorninventory.Entry{Name: "instance-manager", Mode: 0o600})
	case "changed":
		if r.rootCalls > 1 {
			entries = append(entries, longhorninventory.Entry{Name: "changed", Mode: uint32(os.ModeDir), IsDir: true})
		}
	case "error":
		return longhorninventory.Listing{Complete: true, Entries: entries}, errors.New("private-parent-error")
	}
	return longhorninventory.Listing{Complete: r.mode != "partial", Entries: entries}, nil
}

func (r *unusedParentReaderFixture) ListBlockLayout(context.Context) (longhorninventory.BlockLayoutReport, error) {
	size := r.ephemeralSize
	if size == 0 {
		size = 270 << 30
	}
	rawPhase := "waiting"
	if r.rawSize != 0 {
		rawPhase = "ready"
	}
	return longhorninventory.BlockLayoutReport{VolumeStatuses: 2, DiscoveredVolumes: 1, EphemeralPhase: "ready", EphemeralSizeBytes: size, RawPresent: true, RawPhase: rawPhase, RawSizeBytes: r.rawSize, Digest: strings.Repeat("a", 64)}, nil
}

func TestUnusedPreparationQualifiesStableParentAbsenceWithoutAReplicaPath(t *testing.T) {
	for _, mode := range []string{"cache directories only", "instance manager state", "replicas", "backing-images", "foreign directory", "file", "instance manager file", "partial", "changed", "error"} {
		t.Run(mode, func(t *testing.T) {
			f, p := unusedPreparationAPI(t)
			var readers []*unusedParentReaderFixture
			p.reader = func(context.Context, string) (nativeReplicaReader, func() error, error) {
				f.nativeCalls++
				r := &unusedParentReaderFixture{temporaryNativeReader: temporaryNativeReader{boot: text(f.base.node, "status", "nodeInfo", "bootID")}, mode: mode}
				readers = append(readers, r)
				return r, func() error { return nil }, nil
			}
			err := p.prepare(context.Background())
			if mode == "cache directories only" || mode == "instance manager state" {
				if err != nil || f.base.resets != 1 || len(readers) < 3 {
					t.Fatalf("positive stable parent absence did not reach the guarded reset: err=%v resets=%d observations=%d", err, f.base.resets, len(readers))
				}
				observations := 0
				for _, r := range readers {
					if r.rootCalls != 0 && r.rootCalls != 2 {
						t.Fatal("reset skipped an independent parent observation")
					}
					if r.rootCalls == 2 {
						observations++
					}
				}
				if observations < 3 {
					t.Fatal("reset lacked initial and two post-drain parent observations")
				}
			} else if err == nil || f.base.resets != 0 || strings.Contains(err.Error(), "private-parent-error") {
				t.Fatal("unqualified parent inventory allowed reset or exposed provider details")
			}
			named := map[string]string{"replicas": "unexpected=dir:replicas]", "backing-images": "unexpected=dir:backing-images]",
				"foreign directory": "unexpected=dir:#", "file": "files=1 other=1 replicas=false backing-images=false unexpected=file:#",
				"instance manager file": "directories=4 files=1 other=0 replicas=false backing-images=false unexpected=file:instance-manager]"}
			if want, ok := named[mode]; ok && (!strings.Contains(err.Error(), "the storage root holds more than its unused cache directories") || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "foreign") || strings.Contains(err.Error(), "=unexpected")) {
				t.Fatalf("hold did not classify what the storage root holds: %v", err)
			}
		})
	}
}

func TestUnusedTemporaryPreparationHoldsBeforeResetOnLostEvidence(t *testing.T) {
	for _, scenario := range []string{"missing baseline", "native data", "native data after drain", "foreign pin", "unready peer", "source changed", "layout changed"} {
		t.Run(scenario, func(t *testing.T) {
			f, p := unusedPreparationAPI(t)
			switch scenario {
			case "missing baseline":
				f.missingBaseline = true
			case "native data":
				f.badNativeAfter = 1
			case "native data after drain":
				f.badNativeAfter = 2
			case "foreign pin":
				f.base.s.nodes[4]["metadata"].(object)["annotations"].(object)[capacityOwnerAnnotation] = "foreign"
			case "unready peer":
				f.base.s.nodes[5]["status"].(object)["conditions"] = []any{}
			case "source changed":
				f.base.staleSource = true
			case "layout changed":
				f.base.staleLayout = true
			}
			if p.prepare(context.Background()) == nil || f.base.resets != 0 {
				t.Fatal("lost evidence authorized a temporary reset")
			}
		})
	}
}

func TestUncertainTemporaryResetIsNeverReplayed(t *testing.T) {
	f, p := unusedPreparationAPI(t)
	f.base.resetError, f.noRecovery = true, true
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.afterReset = cancel
	if p.prepare(ctx) == nil || f.base.resets != 1 || p.j.Phase != "reset-requested" {
		t.Fatal("uncertain reset lost its durable intent")
	}
	ctx2, cancel2 := context.WithTimeout(context.Background(), time.Second)
	defer cancel2()
	if p.prepare(ctx2) == nil || f.base.resets != 1 {
		t.Fatal("recovery replayed the uncertain destructive request")
	}
}

func TestUnusedTemporaryCapacityHoldPrecedesJournalAndCordon(t *testing.T) {
	for _, kind := range []string{"logical", "actual"} {
		t.Run(kind, func(t *testing.T) {
			f, p := unusedPreparationAPI(t)
			if kind == "logical" {
				// Below the individual disk size, but above its allocation budget.
				f.base.s.volumes[0]["spec"].(object)["size"] = fmt.Sprint(87 << 30)
			} else {
				f.base.s.volumes[0]["status"].(object)["actualSize"] = float64(63 << 30)
			}
			if p.prepare(context.Background()) == nil || f.base.cm != nil || f.base.resets != 0 || value(f.base.node, "spec", "unschedulable") == true {
				t.Fatal("insufficient capacity was accepted or preparation mutated the worker before holding")
			}
		})
	}
}

func TestUnusedTemporaryCapacityIsRecheckedInBothPostDrainObservations(t *testing.T) {
	for _, growthAt := range []int{1, 2} {
		t.Run(fmt.Sprint(growthAt), func(t *testing.T) {
			f, p := unusedPreparationAPI(t)
			run := p.c.run
			drained, observations := false, 0
			p.c.run = func(ctx context.Context, input []byte, program string, args ...string) ([]byte, error) {
				if program == "kubectl" && len(args) > 3 {
					if drained && len(args) == 5 && args[2] == "get" && args[3] == "nodes" && args[4] == "--output=json" {
						observations++
						if observations == growthAt {
							f.base.s.volumes[0]["status"].(object)["actualSize"] = float64(63 << 30)
						}
					}
				}
				out, err := run(ctx, input, program, args...)
				if err == nil && program == "kubectl" && len(args) > 2 && args[2] == "drain" {
					drained = true
				}
				return out, err
			}
			if p.prepare(context.Background()) == nil || !drained || observations != growthAt || f.base.resets != 0 || p.j.Phase == "reset-requested" || p.j.Phase == "prepared" {
				t.Fatal("post-drain storage growth reached reset intent or was not observed")
			}
		})
	}
}

func TestTemporaryPreparationRebindsIdentityAndStorageBeforeResumingWrites(t *testing.T) {
	for _, scenario := range []string{"storage enabled", "node replaced", "unexpected reboot"} {
		t.Run(scenario, func(t *testing.T) {
			f, p := unusedPreparationAPI(t)
			if err := p.beginUnused(context.Background()); err != nil {
				t.Fatal(err)
			}
			switch scenario {
			case "storage enabled":
				f.base.storage["spec"].(object)["allowScheduling"] = true
			case "node replaced":
				f.base.node["metadata"].(object)["uid"] = "replacement"
			case "unexpected reboot":
				f.base.node["status"].(object)["nodeInfo"].(object)["bootID"] = "12345678-1234-4234-8234-000000000099"
			}
			if p.prepare(context.Background()) == nil || f.base.resets != 0 || value(f.base.node, "spec", "unschedulable") == true || text(f.base.node, "metadata", "annotations", capacityOwnerAnnotation) != "" {
				t.Fatal("changed storage or node identity reached a preparation write")
			}
		})
	}
}

func TestTemporaryCordonRequiresObservedPoolProtection(t *testing.T) {
	f, p := unusedPreparationAPI(t)
	f.dropPinWrites = true
	if p.prepare(context.Background()) == nil || f.base.resets != 0 || value(f.base.node, "spec", "unschedulable") == true {
		t.Fatal("an acknowledgement without live scale-down protection reached the worker cordon")
	}
}

// Talos records a volume's UUID only when it finds the volume at boot, so a
// replacement still on the boot that created EPHEMERAL reports none. Only the
// pre-staged replacement binds the LUKS UUID it reads from the partition.
func TestPreStagedReplacementBindsTheLuksIdentityOfAnUnlocatedEphemeral(t *testing.T) {
	const partition, located = "12345678-1234-4234-8234-000000000045", "12345678-1234-4234-8234-000000000046"
	for _, mode := range []string{"first boot", "located", "ordinary preparation", "wrong partition", "missing"} {
		t.Run(mode, func(t *testing.T) {
			f, p := preStagedPreparationAPI(t, 144<<30)
			if mode == "ordinary preparation" {
				f, p = unusedPreparationAPI(t)
				p.staging = true
			}
			run := p.c.run
			p.c.run = func(ctx context.Context, input []byte, program string, args ...string) ([]byte, error) {
				data, err := run(ctx, input, program, args...)
				if err != nil || mode == "located" || f.base.postReset || program != "talosctl" || len(args) != 5 ||
					args[2] != "volumestatus" || args[3] != "EPHEMERAL" {
					return data, err
				}
				var volume object
				if err := json.Unmarshal(data, &volume); err != nil {
					t.Fatal(err)
				}
				spec := valueObject(volume, "spec")
				delete(spec, "uuid")
				spec["partitionUUID"] = partition
				return json.Marshal(volume)
			}
			open := p.reader
			reads := 0
			p.reader = func(ctx context.Context, address string) (nativeReplicaReader, func() error, error) {
				reader, closeReader, err := open(ctx, address)
				if parent, ok := reader.(*unusedParentReaderFixture); ok {
					parent.rebuilt = func(partitionUUID string) (string, error) {
						reads++
						switch {
						case mode == "located" || partitionUUID != partition || mode == "wrong partition":
							return "", errors.New("native partition mismatch")
						case mode == "missing":
							return "", nil
						}
						return located, nil
					}
				}
				return reader, closeReader, err
			}
			err := p.prepare(context.Background())
			switch mode {
			case "first boot":
				if err != nil || p.j.Phase != "prepared" || p.j.EphemeralUUID != located || reads != 1 || f.base.resets != 1 {
					t.Fatalf("an unlocated EPHEMERAL was not bound by its LUKS identity: phase=%s uuid=%s reads=%d err=%v", p.j.Phase, p.j.EphemeralUUID, reads, err)
				}
			case "located":
				if err != nil || p.j.Phase != "prepared" || p.j.EphemeralUUID == "" || reads != 0 {
					t.Fatalf("a located EPHEMERAL read its identity natively: reads=%d err=%v", reads, err)
				}
			default:
				if err == nil || f.base.cm != nil || f.layoutWrites != 0 || f.base.resets != 0 || value(f.base.node, "spec", "unschedulable") == true {
					t.Fatalf("an EPHEMERAL without a proven identity was written: err=%v", err)
				}
			}
		})
	}
}

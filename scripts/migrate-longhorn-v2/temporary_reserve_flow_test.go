package main

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	jsonpatch "gopkg.in/evanphx/json-patch.v4"

	"github.com/devantler-tech/platform/internal/longhorninventory"
)

type reserveFlowReader struct {
	*activationBootReader
	identity longhorninventory.RetainedLayoutIdentity
}

func (r reserveFlowReader) ListRetainedBlockLayout(_ context.Context, closed bool) (longhorninventory.BlockLayoutReport, longhorninventory.RetainedLayoutIdentity, error) {
	if closed {
		return longhorninventory.BlockLayoutReport{}, longhorninventory.RetainedLayoutIdentity{}, errInventory
	}
	return longhorninventory.BlockLayoutReport{RawExtentObserved: true, EphemeralPhase: "ready", EphemeralSizeBytes: 42 << 30,
		EphemeralLUKS2: true, EphemeralLockedToState: true, EphemeralNodeIDOnly: true}, r.identity, nil
}

// reserveFlow models the cluster around one registration. Longhorn's reaction
// to each accepted disk write is the only state it supplies on its own.
type reserveFlow struct {
	t          *testing.T
	a          temporaryV2Activation
	worker     object
	inventory  *activationAPI
	receipt    object
	archive    object
	writes     []string
	current    string
	afterWrite func(string)
	identity   longhorninventory.RetainedLayoutIdentity
	failNext   atomic.Int32
	broken     bool
	onSource   func()
}

const reserveFlowDisk = "12345678-1234-4234-8234-000000000061"

func newReserveFlow(t *testing.T) *reserveFlow {
	t.Helper()
	poll := readinessPoll
	readinessPoll = time.Millisecond
	t.Cleanup(func() { readinessPoll = poll })
	api, a := recoveryStorageAPI(t)
	f := &reserveFlow{t: t, inventory: api, current: a.source}
	_, record, err := a.read(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	target := record.Targets[temporaryReserveSelection]
	for _, storage := range api.s.storageNodes {
		if text(storage, "metadata", "name") == target.Name {
			f.worker = storage
		}
	}
	// The shared fixtures use readable names where the cluster issues UUIDs.
	replace := strings.NewReplacer(text(api.record, "metadata", "uid"), "12345678-1234-4234-8234-000000000062",
		target.LonghornUID, "12345678-1234-4234-8234-000000000063", target.PreparationUID, "12345678-1234-4234-8234-000000000064")
	for _, o := range append(append([]object{api.record}, api.s.storageNodes...), slices.Collect(maps.Values(api.preparations))...) {
		raw, err := json.Marshal(o)
		if err != nil {
			t.Fatal(err)
		}
		var updated object
		if err := json.Unmarshal([]byte(replace.Replace(string(raw))), &updated); err != nil {
			t.Fatal(err)
		}
		clear(o)
		maps.Copy(o, updated)
	}
	address := ""
	for _, node := range api.s.nodes {
		if text(node, "metadata", "name") == target.Name {
			if address, err = workerPrivateAddress(node); err != nil {
				t.Fatal(err)
			}
		}
	}
	f.worker["apiVersion"], f.worker["kind"] = "longhorn.io/v1beta2", "Node"
	var prepared journal
	if err := json.Unmarshal([]byte(text(api.preparations[temporaryReserveSelection], "data", "record")), &prepared); err != nil {
		t.Fatal(err)
	}
	f.identity = longhorninventory.RetainedLayoutIdentity{PartitionUUID: prepared.RetainedRawUUID, ExtentDigest: prepared.RetainedExtentDigest,
		EphemeralUUID: target.EphemeralUUID, StageStatusPresent: true, StagePartitionUUID: target.RawPartitionUUID}
	reader, read := a.reader, a.c.run
	a.reader = func(ctx context.Context, address string) (nativeReplicaReader, func() error, error) {
		native, done, err := reader(ctx, address)
		if boot, ok := native.(*activationBootReader); ok {
			return reserveFlowReader{boot, f.identity}, done, err
		}
		return native, done, err
	}
	a.c.run = func(ctx context.Context, input []byte, program string, args ...string) ([]byte, error) {
		switch {
		case program == "git":
			if f.onSource != nil {
				f.onSource()
			}
			return []byte(f.current + "\trefs/heads/main\n"), nil
		case program == "talosctl" && slices.Equal(args[1:], []string{"get", "volumeconfig", "--output=json"}):
			return reserveFlowConfigs()
		case program == "talosctl" && slices.Equal(args[1:], []string{"get", "discoveredvolume", "--output=json"}):
			return json.Marshal(object{"metadata": object{"namespace": "runtime", "type": "DiscoveredVolumes.block.talos.dev", "id": "dm-7"},
				"spec": object{"type": "disk", "dev_path": "/dev/dm-7"}})
		case program == "talosctl" && args[0] == "--nodes="+address && slices.Equal(args[1:], []string{"get", "volumestatus", "r-longhorn", "--output=json"}):
			raw, _ := rawFixture()
			spec := valueObject(raw, "spec")
			spec["partitionUUID"], spec["location"], spec["mountLocation"] = prepared.RetainedRawUUID, "/dev/sda7", "/dev/dm-7"
			return json.Marshal(raw)
		case program == "kubectl" && len(args) > 2 && (args[2] == "create" || args[2] == "patch"):
			return f.write(input, args[2:])
		case program == "kubectl" && len(args) > 4 && args[2] == "get" && args[3] == "configmap" && args[4] == temporaryReserveJournal:
			if f.failNext.Add(-1) >= 0 {
				return nil, errors.New("the API server did not answer")
			}
			return reserveFlowObject(f.receipt)
		case program == "kubectl" && len(args) > 4 && args[2] == "get" && args[3] == "configmap" && strings.HasPrefix(args[4], "longhorn-v2-db-proof-"):
			if f.archive != nil && args[4] == text(f.archive, "metadata", "name") {
				return json.Marshal(f.archive)
			}
			return nil, nil
		}
		return read(ctx, input, program, args...)
	}
	a.c.reader = a.reader
	f.a = a
	return f
}

func reserveFlowObject(o object) ([]byte, error) {
	if o == nil {
		return nil, nil
	}
	return json.Marshal(o)
}

func reserveFlowConfigs() ([]byte, error) {
	raw, ephemeral := desiredConfigFixture()
	valueObject(ephemeral, "spec", "provisioning", "partitionSpec")["maxSize"] = float64(44 << 30)
	valueObject(ephemeral, "spec", "provisioning", "partitionSpec")["negativeMaxSize"] = false
	stage, _ := desiredConfigFixture()
	valueObject(stage, "metadata")["id"] = temporaryRawID(temporaryReserveSelection)
	valueObject(stage, "spec", "provisioning", "partitionSpec")["minSize"] = float64(144 << 30)
	valueObject(stage, "spec", "provisioning", "partitionSpec")["maxSize"] = float64(144 << 30)
	var output []byte
	for _, config := range []object{raw, ephemeral, stage} {
		metadata := valueObject(config, "metadata")
		metadata["type"], metadata["namespace"], metadata["phase"] = "VolumeConfigs.block.talos.dev", "runtime", "running"
		data, err := json.Marshal(config)
		if err != nil {
			return nil, err
		}
		output = append(append(output, data...), '\n')
	}
	return output, nil
}

func (f *reserveFlow) write(input []byte, args []string) ([]byte, error) {
	f.t.Helper()
	if args[0] == "create" {
		var created object
		if f.receipt != nil || json.Unmarshal(input, &created) != nil || text(created, "metadata", "name") != temporaryReserveJournal {
			f.t.Fatal("registration created something other than its own receipt")
		}
		valueObject(created, "metadata")["uid"], valueObject(created, "metadata")["resourceVersion"] = "12345678-1234-4234-8234-000000000065", "1"
		f.receipt = created
		return json.Marshal(created)
	}
	target, name := f.worker, "node"
	if args[1] == "configmap" && args[2] == temporaryReserveJournal {
		target, name = f.receipt, "seal"
	} else if args[1] != "nodes.longhorn.io" || args[2] != text(f.worker, "metadata", "name") {
		f.t.Fatalf("registration wrote outside its receipt and worker: %v", args)
	}
	before, err := json.Marshal(target)
	if err != nil {
		return nil, err
	}
	patch, err := jsonpatch.DecodePatch(input)
	if err != nil {
		return nil, err
	}
	after, err := patch.Apply(before)
	if err != nil {
		return nil, err
	}
	updated := object{}
	if err := json.Unmarshal(after, &updated); err != nil {
		return nil, err
	}
	clear(target)
	maps.Copy(target, updated)
	version := value(target, "metadata", "resourceVersion").(string)
	valueObject(target, "metadata")["resourceVersion"] = version + "1"
	if name == "node" {
		statuses := valueObject(f.worker, "status", "diskStatus")
		name = "add"
		if statuses[temporaryReserveDiskName] != nil {
			name = "close"
			if f.enabled() {
				name = "enable"
			}
		} else {
			maximum := float64(96 * recoveryGiB)
			if f.broken {
				maximum = float64(40 * recoveryGiB)
			}
			statuses[temporaryReserveDiskName] = object{
				"diskUUID": reserveFlowDisk, "diskPath": text(retainedReserveDiskSpec(false), "path"), "diskType": "block", "diskDriver": "aio",
				"instanceManagerName": text(statuses, "longhorn-v2", "instanceManagerName"),
				"storageMaximum":      maximum, "storageAvailable": float64(95 * recoveryGiB), "storageScheduled": float64(0),
				"scheduledReplica": object{}, "scheduledBackingImage": object{},
				"conditions": []any{object{"type": "Ready", "status": "True"}, object{"type": "Schedulable", "status": "True"}},
			}
		}
	}
	f.writes = append(f.writes, name)
	if f.afterWrite != nil {
		f.afterWrite(name)
	}
	return nil, nil
}

func (f *reserveFlow) enabled() bool {
	return value(f.worker, "spec", "disks", temporaryReserveDiskName, "allowScheduling") == true
}

// The whole protected operation, from an untouched worker to usable capacity:
// the identity is sealed before any placement is allowed, the result is
// readable by every later operation, and a repeat changes nothing.
func TestReserveRegistrationRunsFromUnusedToUsable(t *testing.T) {
	f := newReserveFlow(t)
	if before, err := f.a.observeRecoveryStorage(t.Context(), nil); err != nil || len(before.Disks) != 3 {
		t.Fatalf("the original three disks are the starting point: %v", err)
	}
	if err := f.a.registerRetainedReserve(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(f.writes, []string{"add", "seal", "enable"}) || !f.enabled() {
		t.Fatalf("unexpected order of writes %v", f.writes)
	}
	later := f.a
	later.owner = "10000"
	qualified, err := later.observeRecoveryStorage(t.Context(), nil)
	if err != nil || len(qualified.Disks) != 4 || qualified.Disks[3].DiskUUID != reserveFlowDisk {
		t.Fatalf("a later operation cannot use the registered capacity: %v", err)
	}
	if err := later.registerRetainedReserve(t.Context()); err != nil || len(f.writes) != 3 {
		t.Fatalf("a repeated registration was not a no-op: %v %v", f.writes, err)
	}
}

// A failure after the enable commits must close the disk, keep its identity,
// and leave a state that a later protected run can finish.
func TestReserveRegistrationClosesAndResumesAfterAFailedReadback(t *testing.T) {
	for _, failure := range []string{"main moves", "another extent", "receipt reads fail"} {
		t.Run(failure, func(t *testing.T) {
			f := newReserveFlow(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			identity, source := f.identity, f.current
			f.afterWrite = func(name string) {
				if name != "enable" {
					return
				}
				if failure == "main moves" {
					f.current = strings.Repeat("d", 40)
				} else {
					f.identity.ExtentDigest = strings.Repeat("9", 64)
				}
				if failure == "receipt reads fail" {
					// The failing readback reads no receipt, so the rollback meets these.
					f.failNext.Store(3)
				}
				// The job is cancelled while it waits for the readback.
				time.AfterFunc(20*time.Millisecond, cancel)
			}
			if err := f.a.registerRetainedReserve(ctx); err == nil || !strings.Contains(err.Error(), "reserve scheduling is disabled") {
				t.Fatalf("the failed enable was not closed: %v", err)
			}
			if !slices.Equal(f.writes, []string{"add", "seal", "enable", "close"}) || f.enabled() || value(f.receipt, "immutable") != true {
				t.Fatalf("the sealed reserve did not stay registered and closed: %v", f.writes)
			}
			f.afterWrite, f.current, f.identity = nil, source, identity
			later := f.a
			later.owner = "10000"
			if err := later.registerRetainedReserve(t.Context()); err != nil || !f.enabled() || f.writes[len(f.writes)-1] != "enable" {
				t.Fatalf("a later run could not finish the registration: %v %v", f.writes, err)
			}
		})
	}
}

// Nothing is written while a database recovery is bound to the original disks.
func TestReserveRegistrationHoldsForAnUnfinishedArchive(t *testing.T) {
	f := newReserveFlow(t)
	record := newRecoveredStorageFixture(t).p.record
	f.archive = ownedCNPGJournalFixture(t, record)
	body, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	f.archive["data"] = object{"record": string(body)}
	err = f.a.registerRetainedReserve(t.Context())
	if err == nil || !strings.Contains(err.Error(), "unfinished database recovery") || f.receipt != nil || len(f.writes) != 0 {
		t.Fatalf("registration started under an unfinished recovery: %v %v", f.writes, errors.Unwrap(err))
	}
}

func (f *reserveFlow) reboot() {
	for _, node := range f.inventory.s.nodes {
		if text(node, "metadata", "name") == text(f.worker, "metadata", "name") {
			valueObject(node, "status", "nodeInfo")["bootID"] = "12345678-1234-4234-8234-000000000066"
		}
	}
}

// A reboot keeps the storage. It must block neither the registration nor any
// operation that reads the registered disk afterwards.
func TestReserveSurvivesAWorkerReboot(t *testing.T) {
	for _, moment := range []string{"before registration", "after registration"} {
		t.Run(moment, func(t *testing.T) {
			f := newReserveFlow(t)
			if moment == "before registration" {
				f.reboot()
			}
			if err := f.a.registerRetainedReserve(t.Context()); err != nil {
				t.Fatal(err)
			}
			f.reboot()
			later := f.a
			later.owner = "10000"
			if qualified, err := later.observeRecoveryStorage(t.Context(), nil); err != nil || len(qualified.Disks) != 4 {
				t.Fatalf("a reboot blocked later operations: %v", err)
			}
			if err := later.registerRetainedReserve(t.Context()); err != nil || !f.enabled() {
				t.Fatalf("a reboot closed the reserve: %v", err)
			}
			f.identity.ExtentDigest = strings.Repeat("9", 64)
			if _, err := later.observeRecoveryStorage(t.Context(), nil); err == nil {
				t.Fatal("a replaced extent was accepted after a reboot")
			}
		})
	}
}

// A disk Longhorn never makes usable stays closed, empty and out of the way.
func TestPendingReserveDoesNotBlockOtherOperations(t *testing.T) {
	f := newReserveFlow(t)
	f.broken = true
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	f.afterWrite = func(string) { time.AfterFunc(100*time.Millisecond, cancel) }
	if err := f.a.registerRetainedReserve(ctx); err == nil || !slices.Equal(f.writes, []string{"add"}) || f.enabled() {
		t.Fatalf("an unusable disk was sealed or opened: %v %v", f.writes, err)
	}
	later := f.a
	later.owner = "10000"
	if qualified, err := later.recoveryClaimStorage(t.Context(), "5Gi"); err != nil || len(qualified.Disks) != 3 {
		t.Fatalf("the pending disk blocked an operation on the original three: %v", err)
	}
	replica, err := cloneRecoverySpec(f.inventory.s.replicas[len(f.inventory.s.replicas)-1])
	if err != nil {
		t.Fatal(err)
	}
	replicas := f.inventory.s.replicas
	valueObject(replica, "metadata")["name"], valueObject(replica, "spec")["diskID"] = "stray", reserveFlowDisk
	f.inventory.s.replicas = append(slices.Clone(replicas), replica)
	if _, err := later.observeRecoveryStorage(t.Context(), nil); err == nil {
		t.Fatal("a replica on the pending disk was hidden")
	}
	f.inventory.s.replicas = replicas
	valueObject(f.worker, "spec", "disks", temporaryReserveDiskName)["allowScheduling"] = true
	if _, err := later.observeRecoveryStorage(t.Context(), nil); err == nil {
		t.Fatal("an unsealed disk that accepts placements was left out")
	}
}

// A recovery that starts while the disk is pending is bound to three disks, so
// the identity cannot be sealed under it either.
func TestReserveIdentityIsNotSealedUnderAnUnfinishedArchive(t *testing.T) {
	f := newReserveFlow(t)
	record := newRecoveredStorageFixture(t).p.record
	body, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	f.afterWrite = func(string) {
		f.archive = ownedCNPGJournalFixture(t, record)
		f.archive["data"] = object{"record": string(body)}
	}
	err = f.a.registerRetainedReserve(t.Context())
	if err == nil || !strings.Contains(err.Error(), "unfinished database recovery") || !slices.Equal(f.writes, []string{"add"}) {
		t.Fatalf("the identity was sealed under an unfinished recovery: %v %v", f.writes, err)
	}
}

// Longhorn updates the worker's status while the checks before a write run. That
// must not refuse the registration, but a changed intent still must.
func TestReserveRegistrationWritesTheCurrentWorkerVersion(t *testing.T) {
	bump := func(f *reserveFlow) {
		metadata := valueObject(f.worker, "metadata")
		metadata["resourceVersion"] = text(f.worker, "metadata", "resourceVersion") + "1"
	}
	t.Run("status moves", func(t *testing.T) {
		f := newReserveFlow(t)
		f.onSource = func() { bump(f) }
		if err := f.a.registerRetainedReserve(t.Context()); err != nil || !slices.Equal(f.writes, []string{"add", "seal", "enable"}) {
			t.Fatalf("a status update refused the registration: %v %v", f.writes, err)
		}
	})
	for _, last := range []string{"", "seal"} {
		t.Run("intent moves after "+last, func(t *testing.T) {
			f := newReserveFlow(t)
			change := func() {
				// The receipt exists from the first write on. Before it, the plan is not made yet.
				if f.receipt != nil {
					bump(f)
					valueObject(f.worker, "spec")["evictionRequested"] = true
				}
			}
			want := []string{"add", "seal"}
			if last == "" {
				want = nil
				f.onSource = change
			} else {
				f.afterWrite = func(name string) {
					if name == last {
						f.onSource = change
					}
				}
			}
			if err := f.a.registerRetainedReserve(t.Context()); err == nil || !slices.Equal(f.writes, want) || f.enabled() {
				t.Fatalf("a changed worker was written: %v %v", f.writes, err)
			}
		})
	}
}

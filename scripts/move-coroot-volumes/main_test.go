package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// attempt runs the program and says whether it was killed.
func (c *cluster) attempt(ctx context.Context) (err error, dead bool) {
	defer func() {
		if thrown := recover(); thrown != nil {
			if _, ok := thrown.(killed); !ok {
				panic(thrown)
			}
			dead = true
		}
	}()
	return c.operation().move(ctx), false
}

func TestMove(t *testing.T) {
	c := newCluster(t)
	if err := c.operation().move(t.Context()); err != nil {
		t.Fatal(err)
	}
	c.wants(newClass)

	// Nothing of Coroot is touched before the new storage has proved to work.
	prepared, stopped := slices.Index(c.changes, "create pods coroot-move-prepare"), slices.Index(c.changes, "patch deployments coroot-operator")
	if prepared < 0 || stopped < prepared {
		t.Errorf("Coroot stopped before the new volumes were tried: %v", c.changes)
	}
	done := len(c.changes)
	if err := c.operation().move(t.Context()); err != nil {
		t.Fatal("a second run:", err)
	}
	for _, change := range c.changes[done:] {
		if !strings.HasSuffix(change, " "+guard) {
			t.Errorf("a second run did: %s", change)
		}
	}
	c.wants(newClass)
}

// steps is how many changes one undisturbed run makes.
func steps(t *testing.T) int {
	c := newCluster(t)
	if err := c.operation().move(t.Context()); err != nil {
		t.Fatal(err)
	}
	return len(c.changes)
}

// The run is lost at every point, before and after each change. The next run has to finish. The
// cluster itself reports it if Coroot ever runs on a volume without the newest files.
func TestKilledAnywhere(t *testing.T) {
	for number := range steps(t) {
		for _, late := range []bool{false, true} {
			t.Run(fmt.Sprintf("%d %t", number, late), func(t *testing.T) {
				c := newCluster(t)
				c.before = func(now int) error {
					if now == number && !late {
						panic(killed{})
					}
					return nil
				}
				c.after = func(now int) {
					if now == number && late {
						panic(killed{})
					}
				}
				if err, dead := c.attempt(t.Context()); !dead {
					t.Fatal("was not killed:", err)
				}
				if err, _ := c.attempt(t.Context()); err != nil {
					t.Fatalf("after %q: %v", c.changes[number], err)
				}
				c.wants(newClass)
			})
		}
	}
}

// Something starts the operator again after the run was lost, for example an update of its chart.
func TestKilledAndOperatorStarted(t *testing.T) {
	refused := 0
	for number := range steps(t) {
		t.Run(strconv.Itoa(number), func(t *testing.T) {
			c := newCluster(t)
			c.after = func(now int) {
				if now == number {
					panic(killed{})
				}
			}
			if err, dead := c.attempt(t.Context()); !dead {
				t.Fatal("was not killed:", err)
			}
			c.edit(deployments, space, operator.name, int64(1), "spec", "replicas")
			c.settle()
			err, _ := c.attempt(t.Context())
			if err == nil {
				c.wants(newClass)
				return
			}
			refused++
			if !strings.Contains(err.Error(), "the operator was started again") || !c.guarded() {
				t.Errorf("after %q: %v", c.changes[number], err)
			}
		})
	}
	if refused == 0 {
		t.Error("no run was lost in the middle of the swap")
	}
}

// The run is cancelled at every point. Then Coroot must run, on the old or on the new volumes.
func TestCancelledAnywhere(t *testing.T) {
	back := 0
	for number := range steps(t) {
		t.Run(strconv.Itoa(number), func(t *testing.T) {
			c := newCluster(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			c.after = func(now int) {
				if now == number {
					cancel()
				}
			}
			if err, _ := c.attempt(ctx); err != nil {
				back++
				c.wants(oldClass)
			} else {
				c.wants(newClass)
			}
			c.after = nil
			if err := c.operation().move(t.Context()); err != nil {
				t.Fatal("the next run:", err)
			}
			c.wants(newClass)
		})
	}
	if back == 0 {
		t.Error("no cancelled run went back")
	}
}

// One change fails, wherever that is. Coroot must run afterwards, and the next run must finish.
func TestOneErrorAnywhere(t *testing.T) {
	for number := range steps(t) {
		t.Run(strconv.Itoa(number), func(t *testing.T) {
			c := newCluster(t)
			c.before = func(now int) error {
				if now == number {
					return errors.New("the API did not answer")
				}
				return nil
			}
			err := c.operation().move(t.Context())
			if err == nil {
				c.wants(newClass)
				return
			}
			if !strings.Contains(err.Error(), "the API did not answer") {
				t.Fatal(err)
			}
			for name := range owners {
				if claim := c.get(claims, space, name); claim == nil || text(*claim, "spec", "storageClassName") != oldClass {
					if !strings.Contains(err.Error(), "start the workflow again") && !strings.Contains(err.Error(), "remove the protection") {
						t.Errorf("does not say how to go on: %v", err)
					}
					break
				}
			}
			if err := c.operation().move(t.Context()); err != nil {
				t.Fatal("the next run:", err)
			}
			c.wants(newClass)
		})
	}
}

func TestBrokenCopyGoesBack(t *testing.T) {
	c := newCluster(t)
	c.broken = "data-coroot-prometheus"
	err := c.operation().move(t.Context())
	if err == nil || !strings.Contains(err.Error(), "coroot-move-prometheus did not end well") {
		t.Fatal(err)
	}
	c.wants(oldClass)
	c.broken = ""
	if err := c.operation().move(t.Context()); err != nil {
		t.Fatal(err)
	}
	c.wants(newClass)
}

func TestTooLittleTimeStopsNothing(t *testing.T) {
	c := newCluster(t)
	ctx, cancel := context.WithTimeout(t.Context(), stopNeeds-time.Minute)
	defer cancel()
	if err := c.operation().move(ctx); err == nil {
		t.Fatal("went on")
	}
	if slices.Contains(c.changes, "patch deployments coroot-operator") {
		t.Error("Coroot was stopped")
	}
	c.wants(oldClass)
}

// A backup that still has to copy one of the volumes is waited for before anything stops.
func TestBackupIsWaitedFor(t *testing.T) {
	c := newCluster(t)
	c.add(backups, veleroSpace, object(backups, "Backup", "now", nil, map[string]any{"status": map[string]any{"phase": "InProgress"}}))
	ctx, cancel := context.WithTimeout(t.Context(), stopNeeds+50*time.Millisecond)
	defer cancel()
	if err := c.operation().move(ctx); err == nil || !strings.Contains(err.Error(), "a running backup has not copied") {
		t.Fatal(err)
	}
	if slices.Contains(c.changes, "patch deployments coroot-operator") {
		t.Error("Coroot was stopped")
	}
	c.wants(oldClass)
}

// Something starts the operator after the copy, so the old volumes get newer files than the copies.
func TestOperatorStartedBeforeTheSwap(t *testing.T) {
	c := newCluster(t)
	c.after = func(now int) {
		if strings.HasPrefix(c.changes[now], "patch persistentvolumes ") {
			c.after = nil
			c.edit(deployments, space, operator.name, int64(1), "spec", "replicas")
			c.settle()
		}
	}
	if err := c.operation().move(t.Context()); err == nil || !strings.Contains(err.Error(), "the operator was started again") {
		t.Fatal(err)
	}
	c.wants(oldClass)
	if err := c.operation().move(t.Context()); err != nil {
		t.Fatal(err)
	}
	c.wants(newClass)
}

// The swap cannot go on after the first old claim is gone. Then Coroot must stay down, because it
// would start with old and new volumes mixed.
func TestNoWayBackInTheMiddleOfTheSwap(t *testing.T) {
	const old = "data-coroot-clickhouse-shard-0-0"
	c := newCluster(t)
	c.after = func(now int) {
		if c.changes[now] == "delete persistentvolumeclaims "+old {
			c.edit(claims, space, old+temporary, "other", "metadata", "labels", mark)
		}
	}
	err := c.operation().move(t.Context())
	if err == nil || !strings.Contains(err.Error(), "is not what this program left") || !strings.Contains(err.Error(), "start the workflow again to finish") {
		t.Fatal(err)
	}
	if count(*c.get(deployments, space, operator.name), "spec", "replicas") != 0 || !c.guarded() {
		t.Error("Coroot was started in the middle of the swap")
	}
	c.after = nil
	c.edit(claims, space, old+temporary, "temporary", "metadata", "labels", mark)
	if err := c.operation().move(t.Context()); err != nil {
		t.Fatal(err)
	}
	c.wants(newClass)
}

// A run was lost while Coroot stood still, and the next one has too little time to copy again.
func TestTooLittleTimeAfterAKilledRun(t *testing.T) {
	c := newCluster(t)
	c.after = func(now int) {
		if c.changes[now] == "create pods coroot-move-prometheus" {
			panic(killed{})
		}
	}
	if err, dead := c.attempt(t.Context()); !dead {
		t.Fatal(err)
	}
	c.after = nil
	ctx, cancel := context.WithTimeout(t.Context(), stopNeeds-time.Minute)
	defer cancel()
	if err := c.operation().move(ctx); err == nil || !strings.Contains(err.Error(), "too little time is left") {
		t.Fatal(err)
	}
	c.wants(oldClass)
}

// A run was lost while Coroot stood still, and now a check fails. Coroot must not stay down.
func TestRefusedAfterAKilledRun(t *testing.T) {
	c := newCluster(t)
	c.after = func(now int) {
		if c.changes[now] == "create pods coroot-move-prometheus" {
			panic(killed{})
		}
	}
	if err, dead := c.attempt(t.Context()); !dead {
		t.Fatal(err)
	}
	c.after = nil
	c.add(restores, veleroSpace, object(restores, "Restore", "one", nil, map[string]any{"status": map[string]any{"phase": "InProgress"}}))
	if err := c.operation().move(t.Context()); err == nil || !strings.Contains(err.Error(), "a restore is running") {
		t.Fatal(err)
	}
	c.wants(oldClass)
}

func TestUnprotectedClaimsStayInPlace(t *testing.T) {
	c := newCluster(t)
	c.loose = true
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if err := c.operation().protect(ctx); err == nil || !strings.Contains(err.Error(), "not protected") {
		t.Fatal(err)
	}
}

// One API server knows of the protection before the others do.
func TestProtectionMustHoldEverywhere(t *testing.T) {
	c := newCluster(t)
	if err := c.operation().protect(t.Context()); err != nil {
		t.Fatal(err)
	}
	tries := 0
	for _, action := range c.kube.Actions() {
		if action.GetVerb() == "create" && action.GetResource() == claims {
			tries++
		}
	}
	if tries != 5 {
		t.Errorf("trusted the protection after %d refusals, want 5", tries)
	}
}

// Somebody changes what happens to an old volume when its claim goes, after the first checks.
func TestOldVolumeIsKeptAtTheLastMoment(t *testing.T) {
	const volume = "old-data-coroot-clickhouse-shard-0-0"
	c := newCluster(t)
	c.after = func(now int) {
		if c.changes[now] == "delete statefulsets coroot-coroot" {
			c.edit(volumes, "", volume, "Delete", "spec", "persistentVolumeReclaimPolicy")
		}
	}
	if err := c.operation().move(t.Context()); err == nil || !strings.Contains(err.Error(), "the old volume would not be kept") {
		t.Fatal(err)
	}
	c.wants(oldClass)
	c.after = nil
	c.edit(volumes, "", volume, "Retain", "spec", "persistentVolumeReclaimPolicy")
	if err := c.operation().move(t.Context()); err != nil {
		t.Fatal(err)
	}
	c.wants(newClass)
}

// Every rule is checked before anything is changed.
func TestRefusedBeforeAnyChange(t *testing.T) {
	const claim, volume = "data-coroot-coroot-1", "old-data-coroot-coroot-1"
	tests := []struct {
		name, wantErr string
		disturb       func(c *cluster)
	}{
		{"old volume would be deleted", "would be deleted with its claim", func(c *cluster) {
			c.edit(volumes, "", volume, "Delete", "spec", "persistentVolumeReclaimPolicy")
		}},
		{"old claim is not bound", "does not hold a volume on the old storage", func(c *cluster) { c.edit(claims, space, claim, "Lost", "status", "phase") }},
		{"old volume belongs to another claim", "does not hold a volume on the old storage", func(c *cluster) {
			c.edit(volumes, "", volume, "other", "spec", "claimRef", "uid")
		}},
		{"old volume is not from Hetzner", "does not hold a volume on the old storage", func(c *cluster) {
			c.edit(volumes, "", volume, newDriver, "spec", "csi", "driver")
		}},
		{"claim is on another class", "there is no copy that this program made", func(c *cluster) {
			c.edit(claims, space, claim, newClass, "spec", "storageClassName")
		}},
		{"manifests are not live", "do not ask for longhorn-v2", func(c *cluster) {
			c.edit(coroots, space, "coroot", oldClass, "spec", "clickhouse", "storage", "className")
		}},
		{"a server of Longhorn is down", "only 2 servers have room", func(c *cluster) {
			c.edit(storageNodes, longhorn, "prod-worker-4", []any{map[string]any{"type": "Ready", "status": "False"}}, "status", "conditions")
		}},
		{"a server is closed for copies", "only 2 servers have room", func(c *cluster) {
			c.edit(storageNodes, longhorn, "prod-worker-4", false, "spec", "allowScheduling")
		}},
		{"a disk has too little space", "only 2 servers have room", func(c *cluster) {
			c.edit(storageNodes, longhorn, "prod-worker-4", int64(209<<30), "status", "diskStatus", "disk", "storageAvailable")
		}},
		{"a disk has promised too much", "only 2 servers have room", func(c *cluster) {
			c.edit(storageNodes, longhorn, "prod-worker-4", int64(1151<<30), "status", "diskStatus", "disk", "storageScheduled")
		}},
		{"a size is unknown", "a size is unknown", func(c *cluster) { c.edit(volumes, "", volume, "", "spec", "capacity", "storage") }},
		{"Keeper misses a member", "coroot-clickhouse-keeper is not complete", func(c *cluster) {
			c.edit(statefulSets, space, keeper.name, int64(2), "status", "readyReplicas")
		}},
		{"ClickHouse misses a member", "coroot-clickhouse-shard-0 is not complete", func(c *cluster) {
			c.edit(statefulSets, space, clickhouse.name, int64(1), "status", "readyReplicas")
		}},
		{"Coroot rolls out", "coroot-coroot is not complete", func(c *cluster) {
			c.edit(statefulSets, space, server.name, int64(1), "status", "updatedReplicas")
		}},
		{"Prometheus is not ready", "coroot-prometheus is not complete", func(c *cluster) {
			c.edit(deployments, space, prometheus.name, int64(0), "status", "readyReplicas")
		}},
		{"the pods of the operator are not found", "coroot-operator has 0 pods", func(c *cluster) {
			c.edit(pods, space, "coroot-operator-0", "other", "metadata", "labels", "app.kubernetes.io/name")
		}},
		{"a restore runs", "a restore is running", func(c *cluster) {
			c.add(restores, veleroSpace, object(restores, "Restore", "one", nil, map[string]any{"status": map[string]any{"phase": "InProgress"}}))
		}},
		{"a rollout is judged", "flagger judges", func(c *cluster) { c.edit(canaries, "homepage", "homepage", "Progressing", "status", "phase") }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newCluster(t)
			tt.disturb(c)
			err := c.operation().move(t.Context())
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("got %v, want %q", err, tt.wantErr)
			}
			if len(c.changes) > 0 {
				t.Errorf("changed something first: %v", c.changes)
			}
		})
	}
}

// Every right that a full run uses is asked for before the first change.
func TestRights(t *testing.T) {
	c := newCluster(t)
	c.broken = "data-coroot-prometheus"
	if err := c.operation().move(t.Context()); err == nil {
		t.Fatal("a broken copy was used")
	}
	c.broken = ""
	if err := c.operation().move(t.Context()); err != nil {
		t.Fatal(err)
	}
	used := map[string]bool{}
	for _, action := range c.kube.Actions() {
		if action.GetResource() != reviews {
			used[action.GetVerb()+" "+action.GetResource().Resource] = true
		}
	}
	if len(used) < 20 {
		t.Fatalf("only %d rights are used", len(used))
	}
	for right := range used {
		t.Run(right, func(t *testing.T) {
			c := newCluster(t)
			c.may = func(verb, resource string) bool { return verb+" "+resource != right }
			err := c.operation().move(t.Context())
			if err == nil || !strings.Contains(err.Error(), "this identity may not "+right) {
				t.Fatal(err)
			}
			if len(c.changes) > 0 {
				t.Errorf("changed something first: %v", c.changes)
			}
		})
	}
}

// The volumes that an earlier run left are not counted a second time, and what is still missing is.
func TestRoomForASecondRun(t *testing.T) {
	c := newCluster(t)
	c.broken = "data-coroot-prometheus"
	if err := c.operation().move(t.Context()); err == nil {
		t.Fatal("a broken copy was used")
	}
	c.broken = ""
	s, err := c.operation().state(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	// Five volumes of 10Gi are promised, and 8Gi of each is used. 40% of the disk stays free.
	c.edit(storageNodes, longhorn, "prod-worker-4", int64(1200<<30), "status", "diskStatus", "disk", "storageScheduled")
	c.edit(storageNodes, longhorn, "prod-worker-4", int64(170<<30), "status", "diskStatus", "disk", "storageAvailable")
	if err := c.operation().room(t.Context(), s); err != nil {
		t.Error(err)
	}
	c.edit(storageNodes, longhorn, "prod-worker-4", int64(169<<30), "status", "diskStatus", "disk", "storageAvailable")
	if err := c.operation().room(t.Context(), s); err == nil || !strings.Contains(err.Error(), "only 2 servers have room") {
		t.Error(err)
	}
}

// Only a claim that this program made is ever emptied.
func TestForeignTemporaryClaim(t *testing.T) {
	c := newCluster(t)
	c.add(claims, space, object(claims, "PersistentVolumeClaim", "data-coroot-prometheus"+temporary, nil, map[string]any{
		"spec": map[string]any{"storageClassName": newClass, "volumeName": "theirs"},
	}))
	if err := c.operation().move(t.Context()); err == nil || !strings.Contains(err.Error(), "was not made by this program") {
		t.Fatal(err)
	}
	c.wants(oldClass)
}

func TestVerify(t *testing.T) {
	tests := []struct {
		name, wantErr string
		disturb       func(c *cluster, s state)
	}{
		{"all is well", "", func(*cluster, state) {}},
		{"a volume lost a copy", "2 healthy copies, want 3", func(c *cluster, s state) {
			c.edit(replicas, longhorn, s[2].handle+"-0", "now", "spec", "failedAt")
		}},
		{"a copy is not built yet", "2 healthy copies, want 3", func(c *cluster, s state) {
			c.edit(replicas, longhorn, s[2].handle+"-0", "", "spec", "healthyAt")
		}},
		{"two copies are on one server", "2 healthy copies, want 3", func(c *cluster, s state) {
			c.edit(replicas, longhorn, s[2].handle+"-0", "prod-worker-5", "spec", "nodeID")
		}},
		{"Keeper misses a member", "coroot-clickhouse-keeper is not complete", func(c *cluster, _ state) {
			c.edit(statefulSets, space, keeper.name, int64(2), "status", "readyReplicas")
		}},
		{"Prometheus is not ready", "coroot-prometheus is not complete", func(c *cluster, _ state) {
			c.edit(deployments, space, prometheus.name, int64(0), "status", "readyReplicas")
		}},
		{"a claim is not bound", "is not bound yet", func(c *cluster, s state) { c.edit(claims, space, s[1].name, "Pending", "status", "phase") }},
		{"a template names the old class", "would still make claims on the old storage", func(c *cluster, _ state) {
			c.edit(statefulSets, space, clickhouse.name, []any{map[string]any{"spec": map[string]any{"storageClassName": oldClass}}}, "spec", "volumeClaimTemplates")
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newCluster(t)
			if err := c.operation().move(t.Context()); err != nil {
				t.Fatal(err)
			}
			s, err := c.operation().state(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			tt.disturb(c, s)
			err = c.operation().verify(t.Context())
			if (tt.wantErr == "") != (err == nil) || err != nil && !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("got %v, want %q", err, tt.wantErr)
			}
		})
	}
}

func TestBackups(t *testing.T) {
	type copied struct{ pod, phase string }
	all := []copied{{"coroot-coroot-0", "Completed"}, {"coroot-coroot-1", "Failed"}, {"coroot-prometheus-0", "Canceled"}}
	tests := []struct {
		name    string
		spec    map[string]any
		copies  []copied
		wantErr string
	}{
		{name: "all are copied, the backup goes on elsewhere", copies: all},
		{name: "one is being copied", copies: append(all[:2:2], copied{"coroot-prometheus-0", "InProgress"}), wantErr: "is copying a volume of coroot-prometheus"},
		{name: "one is not copied yet", copies: all[1:], wantErr: "has not copied a volume of coroot-coroot yet"},
		{name: "ClickHouse is copied although it is left out", copies: append(all[:3:3], copied{"coroot-clickhouse-shard-0-1", "New"}), wantErr: "is copying a volume of coroot-clickhouse-shard-0"},
		{name: "another namespace", spec: map[string]any{"includedNamespaces": []any{"openbao"}}},
		{name: "all namespaces", spec: map[string]any{"includedNamespaces": []any{"*"}}, wantErr: "has not copied"},
		{name: "this namespace is left out", spec: map[string]any{"excludedNamespaces": []any{space}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newCluster(t)
			backup := c.add(backups, veleroSpace, object(backups, "Backup", "now", nil, map[string]any{"spec": tt.spec, "status": map[string]any{"phase": "InProgress"}}))
			for i, one := range tt.copies {
				c.add(fileCopies, veleroSpace, object(fileCopies, "PodVolumeBackup", strconv.Itoa(i), map[string]any{"velero.io/backup-uid": string(backup.GetUID())}, map[string]any{
					"spec":   map[string]any{"volume": "data", "pod": map[string]any{"uid": string(c.get(pods, space, one.pod).GetUID())}},
					"status": map[string]any{"phase": one.phase},
				}))
			}
			ctx, cancel := context.WithTimeout(t.Context(), stopNeeds+50*time.Millisecond)
			defer cancel()
			err := c.operation().backedUp(ctx)
			if (tt.wantErr == "") != (err == nil) || err != nil && !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("got %v, want %q", err, tt.wantErr)
			}
		})
	}
}

// ClickHouse is not waited for, because the backups leave it out by these labels.
func TestBackupsLeaveClickHouseOut(t *testing.T) {
	policy, err := os.ReadFile("../../k8s/providers/hetzner/infrastructure/controllers/velero/config-maps/config-map-daily-volumes.yaml")
	if err != nil {
		t.Fatal(err)
	}
	const rule = `
      - conditions:
          pvcLabels:
            app.kubernetes.io/component: clickhouse
            app.kubernetes.io/managed-by: coroot-operator
            app.kubernetes.io/part-of: coroot
        action:
          type: skip
`
	if !strings.Contains(string(policy), rule) {
		t.Error("the daily backup may copy ClickHouse now, so the program must wait for it too")
	}
}

// The copy itself needs GNU tools, so it is tested where CI runs it.
func TestCopy(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("needs GNU tools")
	}
	if os.Getuid() != os.Getgid() {
		t.Log("the group differs from the user, so the script must refuse")
	}
	type volumes struct{ source, target, mounts string }
	run := func(t *testing.T, id string, v volumes) (string, error) {
		out, err := exec.Command("bash", "-c", copyScript, "copy", v.source, v.target, id, v.mounts).CombinedOutput()
		return string(out), err
	}
	tests := []struct {
		name, want string
		disturb    func(t *testing.T, v volumes)
	}{
		{name: "the same files", want: "VERIFIED"},
		{name: "source can be written", want: "check=source-is-read-only", disturb: func(t *testing.T, v volumes) {
			write(t, v.mounts, fmt.Sprintf("1 1 0:1 / %s rw - ext4 a rw\n1 1 0:2 / %s rw - ext4 b rw\n", v.source, v.target))
		}},
		{name: "target is not a volume", want: "check=target-is-mounted", disturb: func(t *testing.T, v volumes) {
			write(t, v.mounts, fmt.Sprintf("1 1 0:1 / %s ro - ext4 a rw\n", v.source))
		}},
		{name: "source is empty", want: "check=source-has-files", disturb: func(t *testing.T, v volumes) {
			if err := os.RemoveAll(filepath.Join(v.source, "dir")); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "files were rescued", want: "check=source-was-repaired", disturb: func(t *testing.T, v volumes) {
			write(t, filepath.Join(v.source, "lost+found", "#12"), "x")
		}},
		{name: "a pipe", want: "check=source-has-only-own-files", disturb: func(t *testing.T, v volumes) {
			if out, err := exec.Command("mkfifo", filepath.Join(v.source, "dir", "pipe")).CombinedOutput(); err != nil {
				t.Fatal(string(out))
			}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			v := volumes{filepath.Join(dir, "source"), filepath.Join(dir, "target"), filepath.Join(dir, "mounts")}
			for _, made := range []string{"source/lost+found", "source/dir/a b", "target/lost+found", "target/stale/deep"} {
				if err := os.MkdirAll(filepath.Join(dir, made), 0o750); err != nil {
					t.Fatal(err)
				}
			}
			write(t, filepath.Join(v.source, "dir", "file"), strings.Repeat("content", 100000))
			write(t, filepath.Join(v.target, "stale", "deep", "file"), "left by an earlier run")
			write(t, v.mounts, fmt.Sprintf("1 1 0:1 / %s ro - ext4 a rw\n1 1 0:2 / %s rw - ext4 b rw\n", v.source, v.target))
			old := time.Date(2020, 1, 2, 3, 4, 5, 678901234, time.UTC)
			if err := errors.Join(
				os.Link(filepath.Join(v.source, "dir", "file"), filepath.Join(v.source, "dir", "a b", "same\nfile")),
				os.Symlink("/var/lib/clickhouse/somewhere", filepath.Join(v.source, "dir", "link")),
				os.Chtimes(filepath.Join(v.source, "dir", "file"), old, old),
				os.Chmod(filepath.Join(v.source, "dir", "file"), 0o600),
			); err != nil {
				t.Fatal(err)
			}
			if tt.disturb != nil {
				tt.disturb(t, v)
			}
			id := strconv.Itoa(os.Getuid())
			if os.Getuid() != os.Getgid() {
				if out, err := run(t, id, v); err == nil || !strings.Contains(out, "check=identity") {
					t.Fatalf("%v: %s", err, out)
				}
				return
			}
			out, err := run(t, id, v)
			if (tt.want == "VERIFIED") != (err == nil) || !strings.Contains(out, tt.want) {
				t.Fatalf("%v: %s, want %s", err, out, tt.want)
			}
			if err != nil {
				return
			}
			if _, err := os.Stat(filepath.Join(v.target, "stale")); !os.IsNotExist(err) {
				t.Error("files of an earlier run are left")
			}
			one, oneErr := os.Stat(filepath.Join(v.target, "dir", "file"))
			two, twoErr := os.Stat(filepath.Join(v.target, "dir", "a b", "same\nfile"))
			link, linkErr := os.Readlink(filepath.Join(v.target, "dir", "link"))
			if err := errors.Join(oneErr, twoErr, linkErr); err != nil {
				t.Fatal(err)
			}
			if !os.SameFile(one, two) || !one.ModTime().Equal(old) || one.Mode().Perm() != 0o600 || link != "/var/lib/clickhouse/somewhere" {
				t.Error("a link, a time or a mode is not the same")
			}
		})
	}
}

func write(t *testing.T, name, content string) {
	t.Helper()
	if err := os.WriteFile(name, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

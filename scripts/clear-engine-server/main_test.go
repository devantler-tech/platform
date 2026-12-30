package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

type cluster struct {
	t       *testing.T
	volumes []volume
	patches []string
	// after changes a volume once Longhorn has seen the change.
	after func(c *cluster, v *volume)
	// before changes the volumes just before a change arrives.
	before func(c *cluster)
	clock  time.Time
	// labels and restarts belong to the pod of a claim. gone and upgrade spoil the other reads.
	labels   map[string]map[string]string
	restarts int
	unready  bool
	copies   int
	upgrade  string
}

func vol(name, claim, used, engine, pin string) volume {
	var v volume
	v.Metadata.Name, v.Metadata.UID = name, "uid-"+name
	v.Spec.DataEngine, v.Spec.NodeID, v.Spec.EngineNodeID = "v2", used, pin
	v.Status.State, v.Status.Robustness = "attached", "healthy"
	v.Status.CurrentNodeID, v.Status.CurrentEngineNodeID = used, engine
	v.Status.KubernetesStatus.Namespace, v.Status.KubernetesStatus.PVCName, _ = strings.Cut(claim, "/")
	return v
}

func (c *cluster) find(name string) *volume {
	for i := range c.volumes {
		if c.volumes[i].Metadata.Name == name {
			return &c.volumes[i]
		}
	}
	c.t.Fatalf("unknown volume %s", name)
	return nil
}

// pod names the pod of a claim: in OpenBao, one pod has two claims.
func (c *cluster) pod(v volume) string {
	if v.Status.KubernetesStatus.Namespace == "openbao" {
		_, name, _ := strings.Cut(v.Status.KubernetesStatus.PVCName, "-")
		return name
	}
	return "pod-" + v.Metadata.Name
}

func (c *cluster) call(_ context.Context, args ...string) ([]byte, error) {
	switch {
	case args[0] == "get" && args[1] == "pods":
		var pods []map[string]any
		for _, v := range c.volumes {
			if v.Status.KubernetesStatus.Namespace != args[3] {
				continue
			}
			pods = append(pods, map[string]any{
				"metadata": map[string]any{"uid": c.pod(v), "labels": c.labels[v.claim()]},
				"spec":     map[string]any{"volumes": []any{map[string]any{"persistentVolumeClaim": map[string]any{"claimName": v.Status.KubernetesStatus.PVCName}}}},
				"status":   map[string]any{"phase": "Running", "containerStatuses": []any{map[string]any{"ready": !c.unready, "restartCount": c.restarts}}},
			})
		}
		return json.Marshal(map[string]any{"items": pods})
	case args[0] == "get" && args[1] == "replicas.longhorn.io":
		var replicas []map[string]any
		for i := range 3 + c.copies {
			replicas = append(replicas, map[string]any{
				"spec":   map[string]any{"nodeID": fmt.Sprintf("store-%d", i), "volumeName": strings.TrimPrefix(args[3], "longhornvolume=")},
				"status": map[string]any{"currentState": "running"},
			})
		}
		return json.Marshal(map[string]any{"items": replicas})
	case args[0] == "get" && args[1] == "instancemanagerupgrades.longhorn.io":
		return []byte(`{"items":[{"status":{"state":"completed"}},{"status":{"state":"completed` + c.upgrade + `"}}]}`), nil
	case args[0] == "get" && args[2] == "-o":
		return json.Marshal(map[string]any{"items": c.volumes})
	case args[0] == "get":
		return json.Marshal(c.find(args[2]))
	case args[0] == "patch":
		if c.before != nil {
			c.before(c)
		}
		v := c.find(args[2])
		var steps []map[string]string
		if err := json.Unmarshal([]byte(args[5]), &steps); err != nil {
			return nil, err
		}
		fields := map[string]*string{
			"/metadata/uid": &v.Metadata.UID, "/spec/nodeID": &v.Spec.NodeID, "/spec/engineNodeID": &v.Spec.EngineNodeID,
			"/status/currentNodeID": &v.Status.CurrentNodeID, "/status/currentEngineNodeID": &v.Status.CurrentEngineNodeID,
			"/spec/migrationNodeID": &v.Spec.MigrationNodeID, "/status/state": &v.Status.State,
			"/status/robustness": &v.Status.Robustness, "/status/switchoverState": &v.Status.SwitchoverState,
		}
		for _, s := range steps {
			if s["op"] == "test" && *fields[s["path"]] != s["value"] {
				return nil, fmt.Errorf("the test of %s failed", s["path"])
			}
			if s["op"] == "replace" {
				if s["path"] != "/spec/engineNodeID" {
					c.t.Fatalf("changed %s", s["path"])
				}
				v.Spec.EngineNodeID = s["value"]
			}
		}
		c.patches = append(c.patches, args[2]+"="+v.Spec.EngineNodeID)
		if c.after != nil {
			c.after(c, v)
		}
		return nil, nil
	}
	c.t.Fatalf("unexpected call %v", args)
	return nil, nil
}

func (c *cluster) run(name string) (string, bool, error) {
	var out bytes.Buffer
	o := operation{call: c.call, out: &out, now: func() time.Time { return c.clock }, sleep: func(d time.Duration) { c.clock = c.clock.Add(d) }}
	known, err := o.run(context.Background(), name)
	return out.String(), known, err
}

func three() []volume {
	return []volume{
		vol("c", "fleetdm/data-fleetdm-mysql-0", "one", "two", "two"),
		vol("b", "beta/data", "two", "two", "two"),
		vol("a", "alpha/data", "one", "one", "one"),
		vol("free", "alpha/free", "one", "one", ""),
	}
}

func TestObserveChangesNothing(t *testing.T) {
	c := &cluster{t: t, volumes: three()}
	out, _, err := c.run("observe-engine-servers")
	if err != nil || len(c.patches) != 0 || !strings.Contains(out, "3 volumes have") || !strings.Contains(out, "engine on another server") {
		t.Fatalf("%v %v\n%s", err, c.patches, out)
	}
}

func TestClearReleasesOnlyEnginesInPlace(t *testing.T) {
	c := &cluster{t: t, volumes: append(three(), func() volume {
		v := vol("d", "gamma/unused", "", "", "one")
		v.Status.State, v.Status.Robustness = "detached", "unknown"
		return v
	}())}
	out, _, err := c.run("clear-engine-servers")
	if err != nil || strings.Join(c.patches, " ") != "a= b=" {
		t.Fatalf("%v %v\n%s", err, c.patches, out)
	}
	if !strings.Contains(out, "LEFT fleetdm/data-fleetdm-mysql-0") || !strings.Contains(out, "LEFT gamma/unused") {
		t.Fatal(out)
	}
}

func TestClearChangesNothingWhenAVolumeIsNotAtRest(t *testing.T) {
	for name, spoil := range map[string]func(*volume){
		"degraded":     func(v *volume) { v.Status.Robustness = "degraded" },
		"attaching":    func(v *volume) { v.Status.State = "attaching" },
		"other server": func(v *volume) { v.Spec.NodeID = "three" },
		"switching":    func(v *volume) { v.Status.SwitchoverState = "finalizing" },
		"migrating":    func(v *volume) { v.Spec.MigrationNodeID = "three" },
		"engine moves": func(v *volume) { v.Spec.EngineNodeID = "three" },
		"old engine":   func(v *volume) { v.Spec.DataEngine = "v1" },
	} {
		c := &cluster{t: t, volumes: three()}
		spoil(&c.volumes[1])
		if _, _, err := c.run("clear-engine-servers"); err == nil || len(c.patches) != 0 {
			t.Errorf("%s: %v %v", name, err, c.patches)
		}
	}
}

func TestNothingIsChangedWithoutThreeCopiesOrDuringAnUpgrade(t *testing.T) {
	for _, c := range []*cluster{{copies: -1}, {upgrade: "-not"}} {
		c.t, c.volumes = t, three()
		for _, name := range []string{"clear-engine-servers", "move-engine-fleet-database"} {
			if _, _, err := c.run(name); err == nil || len(c.patches) != 0 {
				t.Errorf("%s: %v %v", name, err, c.patches)
			}
		}
	}
}

func TestARestartedProgramStopsIt(t *testing.T) {
	c := &cluster{t: t, volumes: three(), after: func(c *cluster, _ *volume) { c.restarts++ }}
	if _, _, err := c.run("clear-engine-servers"); err == nil || len(c.patches) != 1 {
		t.Fatalf("%v %v", err, c.patches)
	}
}

func TestTheOrderIsStandbyMainCopyAndActiveLast(t *testing.T) {
	c := &cluster{t: t, volumes: []volume{
		vol("active", "openbao/data-openbao-0", "one", "one", "one"),
		vol("waiting", "openbao/data-openbao-1", "two", "two", "two"),
		vol("audit-active", "openbao/audit-openbao-0", "one", "one", "one"),
		vol("other", "openbao/data-openbao-2", "two", "two", "two"),
		vol("audit-waiting", "openbao/audit-openbao-1", "two", "two", "two"),
		vol("main", "db/db-1", "one", "one", "one"),
		vol("standby", "db/db-2", "two", "two", "two"),
		vol("first", firstClaim, "one", "one", "one"),
	}, labels: map[string]map[string]string{
		"openbao/data-openbao-0":  {"openbao-active": "true"},
		"openbao/audit-openbao-0": {"openbao-active": "true"},
		"db/db-1":                 {"cnpg.io/instanceRole": "primary"},
		"db/db-2":                 {"cnpg.io/instanceRole": "replica"},
	}}
	for _, step := range [][2]string{
		{"clear-first-engine-server", "first="},
		{"clear-engine-servers", "first= standby= main="},
		{"clear-openbao-engine-servers", "first= standby= main= audit-waiting= waiting= other= audit-active= active="},
	} {
		if _, _, err := c.run(step[0]); err != nil || strings.Join(c.patches, " ") != step[1] {
			t.Fatalf("%s: %v %v", step[0], err, c.patches)
		}
	}
}

func TestClearStopsAtTheFirstVolumeThatSuffers(t *testing.T) {
	c := &cluster{t: t, volumes: three(), after: func(_ *cluster, v *volume) { v.Status.Robustness = "degraded" }}
	if _, _, err := c.run("clear-engine-servers"); err == nil || len(c.patches) != 1 {
		t.Fatalf("%v %v", err, c.patches)
	}
}

func TestAVolumeWhoseProgramEndsIsDone(t *testing.T) {
	c := &cluster{t: t, volumes: three(), after: func(_ *cluster, v *volume) {
		v.Status.State, v.Status.Robustness, v.Spec.NodeID, v.Status.CurrentNodeID, v.Status.CurrentEngineNodeID = "detached", "unknown", "", "", ""
	}}
	if _, _, err := c.run("clear-engine-servers"); err != nil || len(c.patches) != 2 {
		t.Fatalf("%v %v", err, c.patches)
	}
}

func TestAVolumeThatChangedSinceItWasReadIsNotChanged(t *testing.T) {
	for name, spoil := range map[string]func(*volume){
		"other server": func(v *volume) { v.Status.CurrentNodeID = "three" },
		"degraded":     func(v *volume) { v.Status.Robustness = "degraded" },
		"detaching":    func(v *volume) { v.Status.State = "detaching" },
		"migrating":    func(v *volume) { v.Spec.MigrationNodeID = "three" },
		"switching":    func(v *volume) { v.Status.SwitchoverState = "switching" },
	} {
		c := &cluster{t: t, volumes: three(), before: func(c *cluster) { spoil(c.find("a")) }}
		if _, _, err := c.run("clear-engine-servers"); err == nil || len(c.patches) != 0 {
			t.Errorf("%s: %v %v", name, err, c.patches)
		}
	}
}

func TestAMoveThatStoppedHalfwayIsNotReportedAsDone(t *testing.T) {
	for name, spoil := range map[string]func(*volume){
		"elsewhere": func(*volume) {},
		"degraded":  func(v *volume) { v.Status.CurrentEngineNodeID, v.Status.Robustness = "one", "degraded" },
		"missing":   func(v *volume) { v.Status.KubernetesStatus.PVCName = "other" },
	} {
		c := &cluster{t: t, volumes: three()}
		c.find("c").Spec.EngineNodeID = ""
		spoil(c.find("c"))
		if _, _, err := c.run("move-engine-fleet-database"); err == nil || len(c.patches) != 0 {
			t.Errorf("%s: %v %v", name, err, c.patches)
		}
	}
}

func TestMoveBringsTheEngineToItsVolume(t *testing.T) {
	c := &cluster{t: t, volumes: three(), after: func(_ *cluster, v *volume) { v.Status.CurrentEngineNodeID = v.Status.CurrentNodeID }}
	out, _, err := c.run("move-engine-fleet-database")
	if err != nil || strings.Join(c.patches, " ") != "c=" || !strings.Contains(out, "from two to one") {
		t.Fatalf("%v %v\n%s", err, c.patches, out)
	}
	if out, _, err := c.run("move-engine-fleet-database"); err != nil || len(c.patches) != 1 || !strings.Contains(out, "OK ") {
		t.Fatalf("a second run: %v %v\n%s", err, c.patches, out)
	}
}

func TestAMoveThatDoesNotFinishWritesNothingMore(t *testing.T) {
	for name, after := range map[string]func(*cluster, *volume){
		"stuck":   func(_ *cluster, v *volume) { v.Status.SwitchoverState = "switching" },
		"ignored": nil,
		"suffers": func(_ *cluster, v *volume) {
			v.Status.CurrentEngineNodeID, v.Status.Robustness = v.Status.CurrentNodeID, "degraded"
		},
	} {
		c := &cluster{t: t, volumes: three(), after: after}
		_, _, err := c.run("move-engine-fleet-database")
		if err == nil || strings.Join(c.patches, " ") != "c=" || !strings.Contains(err.Error(), "volume on one") {
			t.Errorf("%s: %v %v", name, err, c.patches)
		}
	}
}

func TestAProgramThatIsNotReadyOrSealedIsLeftAlone(t *testing.T) {
	c := &cluster{t: t, volumes: three(), unready: true}
	if _, _, err := c.run("clear-engine-servers"); err == nil || len(c.patches) != 0 {
		t.Errorf("not ready: %v %v", err, c.patches)
	}
	c = &cluster{t: t, volumes: []volume{vol("a", "openbao/data-openbao-0", "one", "one", "one")},
		labels: map[string]map[string]string{"openbao/data-openbao-0": {"openbao-sealed": "true"}}}
	if _, _, err := c.run("clear-openbao-engine-servers"); err == nil || len(c.patches) != 0 {
		t.Errorf("sealed: %v %v", err, c.patches)
	}
}

func TestEveryOtherOperationIsRefused(t *testing.T) {
	for _, name := range []string{"", "clear", "move-engine-", "move-engine-other", "delete"} {
		c := &cluster{t: t, volumes: three()}
		if _, known, _ := c.run(name); known || len(c.patches) != 0 {
			t.Errorf("%q was accepted", name)
		}
	}
}

func TestTheWorkflowOffersExactlyTheseOperations(t *testing.T) {
	raw, err := os.ReadFile("../../.github/workflows/clear-engine-server.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var w struct {
		On struct {
			Dispatch struct {
				Inputs struct {
					Operation struct {
						Options []string `yaml:"options"`
					} `yaml:"operation"`
				} `yaml:"inputs"`
			} `yaml:"workflow_dispatch"`
		} `yaml:"on"`
	}
	if err := yaml.Unmarshal(raw, &w); err != nil {
		t.Fatal(err)
	}
	program, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	options := w.On.Dispatch.Inputs.Operation.Options
	if len(options) != len(movable)+4 {
		t.Errorf("got %v", options)
	}
	for _, option := range options {
		if !strings.Contains(string(program), "case name == \""+option+"\":") && movable[option] == "" {
			t.Errorf("%s is not an operation of the program", option)
		}
	}
}

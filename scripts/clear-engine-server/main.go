// clear-engine-server clears the engine server that a live upgrade of Longhorn's V2 instance
// managers leaves on a volume (longhorn/longhorn#14878). With it, the engine does not follow the
// volume to another server, and the old server can no longer be emptied. It is temporary: remove
// it when no volume has the field set and Longhorn runs a version with the fix.
//
// PROD_OPERATION names the operation. observe-engine-servers reads only. The clear operations
// handle the volumes whose engine already runs on the server that uses the volume, so no engine
// moves: first one unimportant volume, then all others, then OpenBao's. A database standby comes
// before its main copy, and the active OpenBao pod is last. A move-engine operation handles one
// volume of a fixed list whose engine runs on another server: Longhorn then moves the engine while
// the volume stays in use. copy-mail-files only backs up mail, before its move.
//
// A volume is changed only when it is healthy with three running copies on three servers, no
// instance manager is being upgraded, and it is exactly as it was just read. Afterwards its engine
// must run where the volume is used and its program must not have restarted. The first volume that
// is not so stops the operation. It never sets the field back: during a move that could make
// Longhorn delete the engine that is already in use, while Longhorn itself keeps or restores the
// old engine until the new one works.
//
// It exits 0 when everything asked for is done, 1 when it stopped, and 2 for another operation.
package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"sort"
	"strings"
	"time"
)

const (
	pollInterval = 5 * time.Second
	clearTimeout = 2 * time.Minute
	moveTimeout  = 5 * time.Minute
	copies       = 3
	// firstClaim is the unimportant volume that is tried on its own.
	firstClaim = "testkube/testkube-minio-pv-claim-testkube"
)

// movable maps an operation to the claim whose engine it moves while the volume is in use.
var movable = map[string]string{
	"move-engine-fleet-database":  "fleetdm/data-fleetdm-mysql-0",
	"move-engine-openai-sign-in":  "kagent-credentials/openai-sign-in",
	"move-engine-substrate-files": "ate-system/rustfs-data-v2",
	"move-engine-mail":            "private-mail/email-data-encrypted-1x",
}

type volume struct {
	Metadata struct {
		Name string `json:"name"`
		UID  string `json:"uid"`
	} `json:"metadata"`
	Spec struct {
		DataEngine      string `json:"dataEngine"`
		NodeID          string `json:"nodeID"`
		EngineNodeID    string `json:"engineNodeID"`
		MigrationNodeID string `json:"migrationNodeID"`
	} `json:"spec"`
	Status struct {
		State               string `json:"state"`
		Robustness          string `json:"robustness"`
		CurrentNodeID       string `json:"currentNodeID"`
		CurrentEngineNodeID string `json:"currentEngineNodeID"`
		SwitchoverState     string `json:"switchoverState"`
		KubernetesStatus    struct {
			Namespace string `json:"namespace"`
			PVCName   string `json:"pvcName"`
		} `json:"kubernetesStatus"`
	} `json:"status"`
}

func (v volume) claim() string {
	return v.Status.KubernetesStatus.Namespace + "/" + v.Status.KubernetesStatus.PVCName
}

// check returns why the volume must be left alone, or nil when it is healthy and at rest.
func (v volume) check() error {
	switch {
	case v.Metadata.UID == "" || v.Spec.DataEngine != "v2":
		return errors.New("it is not a readable V2 volume")
	case v.Status.State != "attached" || v.Status.Robustness != "healthy":
		return fmt.Errorf("it is %s and %s", v.Status.State, v.Status.Robustness)
	case v.Spec.NodeID == "" || v.Spec.NodeID != v.Status.CurrentNodeID || v.Status.CurrentEngineNodeID == "":
		return errors.New("it is being connected or disconnected")
	case v.Spec.MigrationNodeID != "" || v.Status.SwitchoverState != "":
		return errors.New("it is being moved")
	case v.Spec.EngineNodeID != "" && v.Spec.EngineNodeID != v.Status.CurrentEngineNodeID:
		return errors.New("its engine is being moved")
	}
	return nil
}

type pod struct {
	Metadata struct {
		UID    string            `json:"uid"`
		Labels map[string]string `json:"labels"`
	} `json:"metadata"`
	Spec struct {
		Volumes []struct {
			Claim struct {
				Name string `json:"claimName"`
			} `json:"persistentVolumeClaim"`
		} `json:"volumes"`
	} `json:"spec"`
	Status struct {
		Phase      string `json:"phase"`
		Containers []struct {
			Ready    bool `json:"ready"`
			Restarts int  `json:"restartCount"`
		} `json:"containerStatuses"`
	} `json:"status"`
}

// program is what uses a volume: its place in the order, and a state that must stay the same.
type program struct {
	rank  int
	state string
}

type operation struct {
	call  func(ctx context.Context, args ...string) ([]byte, error)
	out   io.Writer
	now   func() time.Time
	sleep func(time.Duration)
}

func (o operation) sayf(format string, args ...any) { _, _ = fmt.Fprintf(o.out, format, args...) }

func native(ctx context.Context, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "kubectl", append([]string{"--request-timeout=20s", "-n", "longhorn-system"}, args...)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	output, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("kubectl %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return output, nil
}

// pinned returns the volumes that have an engine server set, in the order of their claims.
func (o operation) pinned(ctx context.Context) ([]volume, error) {
	found, err := o.volumes(ctx)
	return slices.DeleteFunc(found, func(v volume) bool { return v.Spec.EngineNodeID == "" }), err
}

// volumes returns all volumes, in the order of their claims.
func (o operation) volumes(ctx context.Context) ([]volume, error) {
	raw, err := o.call(ctx, "get", "volumes.longhorn.io", "-o", "json")
	if err != nil {
		return nil, err
	}
	var list struct {
		Items []volume `json:"items"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, fmt.Errorf("parse volumes: %w", err)
	}
	if len(list.Items) == 0 {
		return nil, errors.New("no volume was returned")
	}
	found := list.Items
	sort.Slice(found, func(i, j int) bool { return found[i].claim() < found[j].claim() })
	return found, nil
}

func (o operation) read(ctx context.Context, name string) (volume, error) {
	var v volume
	raw, err := o.call(ctx, "get", "volumes.longhorn.io", name, "-o", "json")
	if err != nil {
		return v, err
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		return v, fmt.Errorf("parse volume: %w", err)
	}
	return v, nil
}

// list reads one kind of object. An error is never an empty list.
func list[T any](ctx context.Context, o operation, args ...string) ([]T, error) {
	raw, err := o.call(ctx, append(append([]string{"get"}, args...), "-o", "json")...)
	if err != nil {
		return nil, err
	}
	var found struct {
		Items *[]T `json:"items"`
	}
	if err := json.Unmarshal(raw, &found); err != nil {
		return nil, fmt.Errorf("parse %s: %w", args[0], err)
	}
	if found.Items == nil {
		return nil, fmt.Errorf("parse %s: not a list", args[0])
	}
	return *found.Items, nil
}

// user returns the program that uses the volume.
func (o operation) user(ctx context.Context, v volume) (program, error) {
	pods, err := list[pod](ctx, o, "pods", "-n", v.Status.KubernetesStatus.Namespace)
	if err != nil {
		return program{}, err
	}
	var p program
	var states []string
	for _, one := range pods {
		uses := false
		for _, volume := range one.Spec.Volumes {
			uses = uses || volume.Claim.Name != "" && volume.Claim.Name == v.Status.KubernetesStatus.PVCName
		}
		if !uses || one.Status.Phase == "Succeeded" || one.Status.Phase == "Failed" {
			continue
		}
		labels := one.Metadata.Labels
		for _, container := range one.Status.Containers {
			if !container.Ready {
				return program{}, errors.New("its program is not ready")
			}
		}
		if len(one.Status.Containers) == 0 || labels["openbao-sealed"] != "" && labels["openbao-sealed"] != "false" {
			return program{}, errors.New("its program is not ready, or it is sealed")
		}
		switch {
		case labels["openbao-active"] == "true":
			p.rank = max(p.rank, 3)
		case labels["cnpg.io/instanceRole"] == "primary":
			p.rank = max(p.rank, 2)
		case labels["cnpg.io/instanceRole"] != "":
			p.rank = max(p.rank, 1)
		}
		states = append(states, fmt.Sprintf("%s %v sealed=%s", one.Metadata.UID, one.Status.Containers, labels["openbao-sealed"]))
	}
	if len(states) == 0 {
		return program{}, errors.New("no program uses it")
	}
	sort.Strings(states)
	p.state = strings.Join(states, "; ")
	return p, nil
}

// copied returns nil when the volume has its copies running on different servers.
func (o operation) copied(ctx context.Context, v volume) error {
	type replica struct {
		Spec struct {
			NodeID     string `json:"nodeID"`
			VolumeName string `json:"volumeName"`
			FailedAt   string `json:"failedAt"`
		} `json:"spec"`
		Status struct {
			CurrentState string `json:"currentState"`
		} `json:"status"`
	}
	found, err := list[replica](ctx, o, "replicas.longhorn.io", "-l", "longhornvolume="+v.Metadata.Name)
	if err != nil {
		return err
	}
	servers := map[string]bool{}
	for _, r := range found {
		if r.Spec.VolumeName == v.Metadata.Name && r.Spec.NodeID != "" && r.Spec.FailedAt == "" && r.Status.CurrentState == "running" {
			servers[r.Spec.NodeID] = true
		}
	}
	if len(servers) != copies {
		return fmt.Errorf("it has running copies on %d servers, not %d", len(servers), copies)
	}
	return nil
}

// upgraded returns nil when no instance manager is being upgraded.
func (o operation) upgraded(ctx context.Context) error {
	type upgrade struct {
		Status struct {
			State string `json:"state"`
		} `json:"status"`
	}
	found, err := list[upgrade](ctx, o, "instancemanagerupgrades.longhorn.io")
	if err != nil {
		return err
	}
	for _, u := range found {
		if u.Status.State != "completed" {
			return fmt.Errorf("an upgrade of an instance manager is %q", u.Status.State)
		}
	}
	return nil
}

// set changes only the engine server, and only while the volume is as it was read.
func (o operation) set(ctx context.Context, v volume, server string) error {
	type step struct {
		Op    string `json:"op"`
		Path  string `json:"path"`
		Value string `json:"value"`
	}
	body, err := json.Marshal([]step{
		{"test", "/metadata/uid", v.Metadata.UID},
		{"test", "/spec/nodeID", v.Spec.NodeID},
		{"test", "/spec/engineNodeID", v.Spec.EngineNodeID},
		{"test", "/status/currentNodeID", v.Status.CurrentNodeID},
		{"test", "/status/currentEngineNodeID", v.Status.CurrentEngineNodeID},
		{"test", "/spec/migrationNodeID", v.Spec.MigrationNodeID},
		{"test", "/status/state", v.Status.State},
		{"test", "/status/robustness", v.Status.Robustness},
		{"test", "/status/switchoverState", v.Status.SwitchoverState},
		{"replace", "/spec/engineNodeID", server},
	})
	if err != nil {
		return err
	}
	_, err = o.call(ctx, "patch", "volumes.longhorn.io", v.Metadata.Name, "--type=json", "-p", string(body))
	return err
}

// release clears one volume's engine server and waits until its engine runs where the volume is
// used. It waits before the first look, so that Longhorn has acted on the change.
func (o operation) release(ctx context.Context, before volume, timeout time.Duration) error {
	if err := errors.Join(o.upgraded(ctx), o.copied(ctx, before)); err != nil {
		return err
	}
	user, err := o.user(ctx, before)
	if err != nil {
		return err
	}
	if err := o.set(ctx, before, ""); err != nil {
		return err
	}
	deadline := o.now().Add(timeout)
	for {
		o.sleep(pollInterval)
		v, err := o.read(ctx, before.Metadata.Name)
		if err == nil {
			if v.Metadata.UID != before.Metadata.UID {
				return errors.New("it was replaced by another volume")
			}
			if v.Status.State == "detached" && v.Spec.EngineNodeID == "" {
				return nil // Its program has just ended, so no engine is left anywhere.
			}
			err = v.check()
		}
		if err == nil && v.Spec.EngineNodeID != "" {
			return errors.New("its engine server was set again")
		}
		if err == nil && v.Status.CurrentEngineNodeID == v.Status.CurrentNodeID {
			after, err := o.user(ctx, v)
			if err == nil && after.state != user.state {
				err = errors.New("its program is not as it was before")
			}
			return errors.Join(err, o.copied(ctx, v))
		}
		if err == nil {
			err = errors.New("its engine still runs on another server")
		}
		if !o.now().Before(deadline) {
			return fmt.Errorf("not settled after %s, nothing was set back: %w (move %q, %s, engine on %s, volume on %s)",
				timeout, err, v.Status.SwitchoverState, v.Status.Robustness, v.Status.CurrentEngineNodeID, v.Status.CurrentNodeID)
		}
	}
}

func (o operation) observe(ctx context.Context) error {
	found, err := o.pinned(ctx)
	if err != nil {
		return err
	}
	for _, v := range found {
		note := "engine in place"
		user, unused := o.user(ctx, v)
		if err := v.check(); err != nil {
			note = "NOT READY: " + err.Error()
		} else if v.Status.CurrentEngineNodeID != v.Status.CurrentNodeID {
			note = "engine on another server"
		}
		if err := errors.Join(unused, o.copied(ctx, v)); err != nil {
			note += ", NOT READY: " + err.Error()
		}
		o.sayf("%s: used on %s, engine set to %s, place %d, %s\n", v.claim(), v.Status.CurrentNodeID, v.Spec.EngineNodeID, user.rank, note)
	}
	o.sayf("%d volumes have an engine server set\n", len(found))
	return o.upgraded(ctx)
}

func (o operation) clear(ctx context.Context, wanted func(claim string) bool) error {
	found, err := o.pinned(ctx)
	if err != nil {
		return err
	}
	found = slices.DeleteFunc(found, func(v volume) bool { return !wanted(v.claim()) })
	// Look at all of them first, so that an unhealthy volume stops this before any change.
	for _, v := range found {
		if err := v.check(); err != nil && v.Status.State != "detached" {
			return fmt.Errorf("%s: %w", v.claim(), err)
		}
	}
	users := map[string]program{}
	for _, v := range found {
		if v.Status.State == "detached" {
			continue
		}
		user, err := o.user(ctx, v)
		if err != nil {
			return fmt.Errorf("%s: %w", v.claim(), err)
		}
		users[v.claim()] = user
	}
	// The volumes of one program stay together.
	slices.SortStableFunc(found, func(a, b volume) int {
		one, two := users[a.claim()], users[b.claim()]
		return cmp.Or(one.rank-two.rank, strings.Compare(one.state, two.state))
	})
	for _, old := range found {
		v, err := o.read(ctx, old.Metadata.Name)
		if err != nil {
			return fmt.Errorf("%s: %w", old.claim(), err)
		}
		if v.Spec.EngineNodeID == "" {
			continue
		}
		if err := v.check(); err != nil {
			if v.Status.State == "detached" {
				o.sayf("LEFT %s: it is not in use\n", v.claim())
				continue
			}
			return fmt.Errorf("%s: %w", v.claim(), err)
		}
		if v.Status.CurrentEngineNodeID != v.Status.CurrentNodeID {
			o.sayf("LEFT %s: its engine runs on another server\n", v.claim())
			continue
		}
		if err := o.release(ctx, v, clearTimeout); err != nil {
			return fmt.Errorf("%s: %w", v.claim(), err)
		}
		o.sayf("CLEARED %s\n", v.claim())
	}
	return nil
}

func (o operation) move(ctx context.Context, claim string) error {
	found, err := o.volumes(ctx)
	if err != nil {
		return err
	}
	at := slices.IndexFunc(found, func(v volume) bool { return v.claim() == claim })
	if at < 0 {
		return fmt.Errorf("%s: no volume was found", claim)
	}
	v, err := o.read(ctx, found[at].Metadata.Name)
	if err != nil {
		return fmt.Errorf("%s: %w", claim, err)
	}
	if err := v.check(); err != nil {
		return fmt.Errorf("%s: %w", claim, err)
	}
	if v.Spec.EngineNodeID == "" {
		// An earlier run may have stopped halfway, so this has to be as good as a new move.
		_, unused := o.user(ctx, v)
		if v.Status.CurrentEngineNodeID != v.Status.CurrentNodeID {
			unused = errors.Join(unused, errors.New("its engine still runs on another server"))
		}
		if err := errors.Join(unused, o.copied(ctx, v)); err != nil {
			return fmt.Errorf("%s: %w", claim, err)
		}
		o.sayf("OK %s: its engine runs where it is used\n", claim)
		return nil
	}
	if err := o.release(ctx, v, moveTimeout); err != nil {
		return fmt.Errorf("%s: %w", claim, err)
	}
	o.sayf("MOVED %s: engine from %s to %s\n", claim, v.Status.CurrentEngineNodeID, v.Status.CurrentNodeID)
	return nil
}

func (o operation) run(ctx context.Context, name string) (bool, error) {
	switch {
	case name == "observe-engine-servers":
		return true, o.observe(ctx)
	case name == "clear-first-engine-server":
		return true, o.clear(ctx, func(claim string) bool { return claim == firstClaim })
	case name == "clear-engine-servers":
		return true, o.clear(ctx, func(claim string) bool { return !strings.HasPrefix(claim, "openbao/") })
	case name == "clear-openbao-engine-servers":
		return true, o.clear(ctx, func(claim string) bool { return strings.HasPrefix(claim, "openbao/") })
	case name == "copy-mail-files":
		return true, o.copyMail(ctx)
	case movable[name] != "":
		return true, o.move(ctx, movable[name])
	}
	return false, nil
}

func main() {
	known, err := operation{call: native, out: os.Stdout, now: time.Now, sleep: time.Sleep}.run(context.Background(), os.Getenv("PROD_OPERATION"))
	if !known {
		fmt.Fprintln(os.Stderr, "PROD_OPERATION names no operation of this program")
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "STOPPED: %v\n", err)
		os.Exit(1)
	}
}

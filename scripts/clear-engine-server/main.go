// clear-engine-server clears the engine server that a live upgrade of Longhorn's V2 instance
// managers leaves on a volume (longhorn/longhorn#14878). With it, the engine does not follow the
// volume to another server, and the old server can no longer be emptied. It is temporary: remove
// it when no volume has the field set and Longhorn runs a version with the fix.
//
// PROD_OPERATION names the operation. observe-engine-servers reads only. clear-engine-servers
// handles the volumes whose engine already runs on the server that uses the volume, so no engine
// moves. A move-engine operation handles one volume of a fixed list whose engine runs on
// another server: Longhorn then moves the engine while the volume stays in use. Every volume is
// read again before its change, the change is refused when the volume is not as it was read, and
// the first volume that is not healthy afterwards stops the operation.
//
// It exits 0 when everything asked for is done, 1 when it stopped, and 2 for another operation.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sort"
	"strings"
	"time"
)

const (
	pollInterval = 5 * time.Second
	clearTimeout = 2 * time.Minute
	moveTimeout  = 5 * time.Minute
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
	var found []volume
	for _, v := range list.Items {
		if v.Spec.EngineNodeID != "" {
			found = append(found, v)
		}
	}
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
	if err := o.set(ctx, before, ""); err != nil {
		return err
	}
	deadline := o.now().Add(timeout)
	var last error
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
			return nil
		}
		if err == nil {
			err = errors.New("its engine still runs on another server")
		}
		last = err
		if !o.now().Before(deadline) {
			return fmt.Errorf("not settled after %s: %w", timeout, last)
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
		if err := v.check(); err != nil {
			note = "NOT READY: " + err.Error()
		} else if v.Status.CurrentEngineNodeID != v.Status.CurrentNodeID {
			note = "engine on another server"
		}
		o.sayf("%s: used on %s, engine set to %s, %s\n", v.claim(), v.Status.CurrentNodeID, v.Spec.EngineNodeID, note)
	}
	o.sayf("%d volumes have an engine server set\n", len(found))
	return nil
}

func (o operation) clear(ctx context.Context) error {
	found, err := o.pinned(ctx)
	if err != nil {
		return err
	}
	// Look at all of them first, so that an unhealthy volume stops this before any change.
	for _, v := range found {
		if err := v.check(); err != nil && v.Status.State != "detached" {
			return fmt.Errorf("%s: %w", v.claim(), err)
		}
	}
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
	found, err := o.pinned(ctx)
	if err != nil {
		return err
	}
	for _, old := range found {
		if old.claim() != claim {
			continue
		}
		v, err := o.read(ctx, old.Metadata.Name)
		if err != nil {
			return err
		}
		if err := v.check(); err != nil {
			return fmt.Errorf("%s: %w", claim, err)
		}
		if err := o.release(ctx, v, moveTimeout); err != nil {
			return errors.Join(fmt.Errorf("%s: %w", claim, err), o.undo(ctx, v))
		}
		o.sayf("MOVED %s: engine from %s to %s\n", claim, v.Status.CurrentEngineNodeID, v.Status.CurrentNodeID)
		return nil
	}
	o.sayf("OK %s: no engine server is set\n", claim)
	return nil
}

// undo sets the engine server back while the engine still runs there, so that Longhorn stops
// trying to move it. Once the engine has moved, nothing may be set back.
func (o operation) undo(ctx context.Context, before volume) error {
	v, err := o.read(ctx, before.Metadata.Name)
	if err != nil {
		return fmt.Errorf("not set back: %w", err)
	}
	if v.Metadata.UID != before.Metadata.UID || v.Spec.EngineNodeID != "" ||
		v.Status.CurrentEngineNodeID != before.Status.CurrentEngineNodeID {
		return errors.New("not set back: the volume has changed, look at it")
	}
	if err := o.set(ctx, v, before.Spec.EngineNodeID); err != nil {
		return fmt.Errorf("not set back: %w", err)
	}
	return errors.New("the engine server was set back")
}

func (o operation) run(ctx context.Context, name string) (bool, error) {
	switch {
	case name == "observe-engine-servers":
		return true, o.observe(ctx)
	case name == "clear-engine-servers":
		return true, o.clear(ctx)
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

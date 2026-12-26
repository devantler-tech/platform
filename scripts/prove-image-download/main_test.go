package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
)

const uid = types.UID("made-by-this-run")

type cluster struct {
	t         *testing.T
	events    []corev1.Event
	createErr error
	removeErr error
	getErr    error
	onEvents  func()
	onCreate  func()
	exists    bool
	deletes   int
	clock     time.Time
}

func (c *cluster) call(ctx context.Context, body []byte, args ...string) ([]byte, error) {
	switch {
	case args[0] == "create":
		if c.onCreate != nil {
			c.onCreate()
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if c.createErr != nil {
			return nil, c.createErr
		}
		var pod corev1.Pod
		if err := json.Unmarshal(body, &pod); err != nil {
			c.t.Fatal(err)
		}
		pod.UID, c.exists = uid, true
		return json.Marshal(pod)
	case args[0] == "delete":
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !bytes.Contains(body, []byte(uid)) {
			c.t.Fatalf("delete without this run's identity: %s", body)
		}
		if c.removeErr != nil {
			return nil, c.removeErr
		}
		c.deletes++
		c.exists = false
		return nil, nil
	case args[1] == "events":
		if c.onEvents != nil {
			c.onEvents()
		}
		if c.getErr != nil {
			return nil, c.getErr
		}
		return json.Marshal(corev1.EventList{Items: c.events})
	case args[1] == "pod":
		if c.exists {
			return []byte(uid), nil
		}
		return nil, nil
	}
	c.t.Fatalf("unexpected command %v", args)
	return nil, nil
}

func (c *cluster) run(ctx context.Context) (string, error) {
	var out bytes.Buffer
	c.clock = time.Unix(0, 0)
	err := operation{
		call: c.call, out: &out,
		now:   func() time.Time { return c.clock },
		sleep: func(_ context.Context, d time.Duration) { c.clock = c.clock.Add(d) },
	}.prove(ctx, "prod-worker-3")
	return out.String(), err
}

func pulled(change func(*corev1.Event)) corev1.Event {
	e := corev1.Event{
		Reason: "Pulled", Type: corev1.EventTypeNormal,
		Message:        `Successfully pulled image "` + image + `" in 2s. Image size: 47479661 bytes.`,
		InvolvedObject: corev1.ObjectReference{UID: uid},
		Source:         corev1.EventSource{Host: "prod-worker-3"},
	}
	if change != nil {
		change(&e)
	}
	return e
}

func TestProve(t *testing.T) {
	failed := corev1.Event{
		Reason: "Failed", Type: corev1.EventTypeWarning, Message: "403 Forbidden",
		InvolvedObject: corev1.ObjectReference{UID: uid},
	}
	for name, test := range map[string]struct {
		cluster cluster
		exit    int
		text    string
	}{
		"downloaded":              {cluster{events: []corev1.Event{pulled(nil)}}, 0, "PROVEN prod-worker-3"},
		"refused by the registry": {cluster{events: []corev1.Event{failed}}, 1, "403 Forbidden"},
		"no event at all":         {cluster{}, 1, "nothing reported"},
		"image was there already": {cluster{events: []corev1.Event{pulled(func(e *corev1.Event) {
			e.Message = `Container image "` + image + `" already present on machine`
		})}}, 1, "did not download"},
		"another image": {cluster{events: []corev1.Event{pulled(func(e *corev1.Event) {
			e.Message = `Successfully pulled image "ghcr.io/other" in 2s`
		})}}, 1, "did not download"},
		"another pod": {cluster{events: []corev1.Event{pulled(func(e *corev1.Event) {
			e.InvolvedObject.UID = "earlier"
		})}}, 1, "did not download"},
		"another server": {cluster{events: []corev1.Event{pulled(func(e *corev1.Event) {
			e.Source.Host = "prod-worker-2"
		})}}, 1, "did not download"},
		"events unreadable": {cluster{getErr: errors.New("no answer")}, 1, "no answer"},
		"not created":       {cluster{createErr: errors.New("already exists")}, 3, "already exists"},
		"not removed": {cluster{
			events: []corev1.Event{pulled(nil)}, removeErr: errors.New("no answer"),
		}, 3, "may still be there"},
	} {
		t.Run(name, func(t *testing.T) {
			test.cluster.t = t
			out, err := test.cluster.run(context.Background())
			if got := exitCode(err); got != test.exit {
				t.Fatalf("exit %d, want %d: %v", got, test.exit, err)
			}
			if err != nil {
				out += err.Error()
			}
			if !strings.Contains(out, test.text) {
				t.Fatalf("%q does not contain %q", out, test.text)
			}
			if test.exit != 3 && (test.cluster.exists || test.cluster.deletes != 1) {
				t.Fatal("the test pod was not removed exactly once")
			}
		})
	}
}

func TestCancelledRunRemovesItsPod(t *testing.T) {
	for name, at := range map[string]func(*cluster, func()){
		"while creating": func(c *cluster, cancel func()) { c.onCreate = cancel },
		"while waiting":  func(c *cluster, cancel func()) { c.onEvents = cancel },
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			c := cluster{t: t}
			at(&c, cancel)
			if _, err := c.run(ctx); !errors.Is(err, context.Canceled) || exitCode(err) != 1 {
				t.Fatalf("got %v", err)
			}
			if c.exists || c.deletes != 1 {
				t.Fatal("the test pod was not removed exactly once")
			}
		})
	}
}

func TestPodAsksTheRegistryOnTheChosenServer(t *testing.T) {
	pod := testPod("prod-worker-2")
	if pod.Spec.NodeSelector["kubernetes.io/hostname"] != "prod-worker-2" ||
		pod.Spec.Containers[0].ImagePullPolicy != corev1.PullAlways {
		t.Fatalf("the pod would prove nothing: %+v", pod.Spec)
	}
}

func TestWorkflowOffersExactlyTheseOperations(t *testing.T) {
	workflow, err := os.ReadFile("../../.github/workflows/prove-image-download.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(string(workflow), "- prove-image-download-"); got != len(workers) {
		t.Fatalf("%d operations, want %d", got, len(workers))
	}
	for name := range workers {
		if !strings.Contains(string(workflow), "- "+name+"\n") {
			t.Errorf("%s is missing", name)
		}
	}
}

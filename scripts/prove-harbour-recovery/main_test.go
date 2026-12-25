package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

// cluster is a small Harbour: evicting a copy brings a new one after a delay.
type cluster struct {
	clock              time.Time
	evictions          []string
	evictedAt          time.Time
	returnsAfter       time.Duration
	failFor            int // requests that fail after the eviction
	changedBody        bool
	newImage           string
	ready, allowed     int
	sameNode           bool
	releasing          bool
	refuse             bool
	host               string
	requestsAfterEvict int
}

func fresh() *cluster {
	return &cluster{
		clock: time.Date(2027, 1, 5, 9, 0, 0, 0, time.UTC), returnsAfter: 20 * time.Second,
		newImage: "khoist@sha256:a", ready: 2, allowed: 1, host: "harbour-data.example.test",
	}
}

func (c *cluster) kubectl(_ context.Context, stdin string, args ...string) ([]byte, error) {
	evicted := !c.evictedAt.IsZero()
	back := evicted && c.clock.Sub(c.evictedAt) >= c.returnsAfter
	ready := c.ready
	if evicted && !back {
		ready = 1
	}
	pod := func(id, image, node string) string {
		return fmt.Sprintf(`{"metadata":{"name":"pod-%s","uid":"uid-%s"},"spec":{"nodeName":%q,"containers":[{"image":%q}]},
			"status":{"conditions":[{"type":"Ready","status":"True"}]}}`, id, id, node, image)
	}
	switch args[0] + " " + args[1] {
	case "create --raw":
		c.evictions = append(c.evictions, args[2]+" "+stdin)
		if c.refuse {
			return nil, errors.New("429 disruption budget")
		}
		c.evictedAt = c.clock
		return nil, nil
	case "get deployment":
		return fmt.Appendf(nil, `{"metadata":{"generation":3},"spec":{"replicas":2},"status":{"observedGeneration":3,
			"replicas":2,"updatedReplicas":2,"readyReplicas":%d,"availableReplicas":%d}}`, ready, ready), nil
	case "get pods":
		first, node := pod("a", "khoist@sha256:a", "one"), "two"
		if evicted {
			first = pod("c", c.newImage, "one")
		}
		if c.sameNode {
			node = "one"
		}
		return fmt.Appendf(nil, `{"items":[%s,%s]}`, first, pod("b", "khoist@sha256:a", node)), nil
	case "get poddisruptionbudget":
		return fmt.Appendf(nil, `{"metadata":{"generation":1},"status":{"observedGeneration":1,"disruptionsAllowed":%d}}`, c.allowed), nil
	case "get helmreleases.helm.toolkit.fluxcd.io":
		return fmt.Appendf(nil, `{"metadata":{"generation":1},"status":{"observedGeneration":1,"conditions":[
			{"type":"Ready","status":"True"},{"type":"Reconciling","status":%q}]}}`, map[bool]string{true: "True", false: "False"}[c.releasing]), nil
	case "get httproutes.gateway.networking.k8s.io":
		return fmt.Appendf(nil, `{"spec":{"hostnames":[%q]}}`, c.host), nil
	}
	return nil, fmt.Errorf("unexpected call %v", args)
}

func (c *cluster) fetch(context.Context, string) (int, []byte, error) {
	if c.evictedAt.IsZero() {
		return 200, []byte("same"), nil
	}
	c.requestsAfterEvict++
	if c.requestsAfterEvict <= c.failFor {
		return 503, nil, nil
	}
	if c.changedBody {
		return 200, []byte("other"), nil
	}
	return 200, []byte("same"), nil
}

func (c *cluster) run(mode string) (string, error) {
	var out bytes.Buffer
	err := run(context.Background(), &world{
		kubectl: c.kubectl, fetch: c.fetch, out: &out,
		now:   func() time.Time { return c.clock },
		sleep: func(_ context.Context, d time.Duration) { c.clock = c.clock.Add(d) },
	}, mode)
	return out.String(), err
}

func TestProveRemovesExactlyOneNamedCopy(t *testing.T) {
	c := fresh()
	c.failFor = allowedFailures
	out, err := c.run("prove")
	if err != nil || !strings.Contains(out, "HARBOUR_RECOVERY=PROVED") {
		t.Fatalf("err=%v out=%s", err, out)
	}
	if len(c.evictions) != 1 || !strings.Contains(c.evictions[0], "/pods/pod-a/eviction") ||
		!strings.Contains(c.evictions[0], `"uid":"uid-a"`) {
		t.Fatalf("evictions: %v", c.evictions)
	}
	if elapsed := c.clock.Sub(c.evictedAt); elapsed < c.returnsAfter+calmPeriod {
		t.Fatalf("requests stopped after %s", elapsed)
	}
}

func TestObserveChangesNothing(t *testing.T) {
	c := fresh()
	c.clock = time.Date(2026, 12, 25, 3, 0, 0, 0, time.UTC)
	out, err := c.run("observe")
	if err != nil || !strings.Contains(out, "HARBOUR_RECOVERY=OBSERVED") || len(c.evictions) != 0 {
		t.Fatalf("err=%v out=%s evictions=%v", err, out, c.evictions)
	}
}

func TestProveRefusesBeforeRemovingAnything(t *testing.T) {
	for name, change := range map[string]func(*cluster){
		"before the launch":    func(c *cluster) { c.clock = time.Date(2026, 12, 29, 9, 0, 0, 0, time.UTC) },
		"weekend":              func(c *cluster) { c.clock = time.Date(2027, 1, 9, 9, 0, 0, 0, time.UTC) },
		"night":                func(c *cluster) { c.clock = time.Date(2027, 1, 5, 2, 0, 0, 0, time.UTC) },
		"one copy ready":       func(c *cluster) { c.ready = 1 },
		"same server":          func(c *cluster) { c.sameNode = true },
		"budget refuses":       func(c *cluster) { c.allowed = 0 },
		"release in progress":  func(c *cluster) { c.releasing = true },
		"unexpected hostname":  func(c *cluster) { c.host = "example.test" },
		"hostname with a path": func(c *cluster) { c.host = "harbour-data.example.test/x" },
	} {
		t.Run(name, func(t *testing.T) {
			c := fresh()
			change(c)
			if out, err := c.run("prove"); err == nil || len(c.evictions) != 0 {
				t.Fatalf("err=%v evictions=%v out=%s", err, c.evictions, out)
			}
		})
	}
}

func TestProveReportsWhatWentWrong(t *testing.T) {
	for name, test := range map[string]struct {
		change func(*cluster)
		want   string
	}{
		"refused eviction":  {func(c *cluster) { c.refuse = true }, "run observe before"},
		"visitors noticed":  {func(c *cluster) { c.failFor = allowedFailures + 1 }, "visitors noticed"},
		"different answers": {func(c *cluster) { c.changedBody = true }, "visitors noticed"},
		"slow recovery":     {func(c *cluster) { c.returnsAfter = expectedRecovery + 10*time.Second }, "longer than"},
		"no recovery":       {func(c *cluster) { c.returnsAfter = time.Hour }, "do not remove the other one"},
		"release ran":       {func(c *cluster) { c.newImage = "khoist@sha256:b" }, "another image"},
	} {
		t.Run(name, func(t *testing.T) {
			c := fresh()
			test.change(c)
			out, err := c.run("prove")
			if err == nil || !strings.Contains(err.Error(), test.want) || strings.Contains(out, "PROVED") {
				t.Fatalf("err=%v out=%s", err, out)
			}
			if len(c.evictions) != 1 {
				t.Fatalf("evictions: %v", c.evictions)
			}
		})
	}
}

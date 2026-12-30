package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// cluster answers kubectl from memory.
type cluster struct {
	t       *testing.T
	config  string
	agents  appsv1.DaemonSet
	lists   []metav1.PartialObjectMetadata
	deleted []string
	// beforeRead runs before one list is read.
	beforeRead func(c *cluster)
	// keeps makes a delete report success without deleting, as storage can.
	keeps bool
	// remakes gives a deleted list a successor with the same name.
	remakes bool
}

func list(name, status string) metav1.PartialObjectMetadata {
	return metav1.PartialObjectMetadata{ObjectMeta: metav1.ObjectMeta{
		Name: name, Namespace: namespace, UID: types.UID("uid-" + name), Annotations: map[string]string{statusKey: status},
	}}
}

func healthy(t *testing.T) *cluster {
	return &cluster{
		t: t, config: `{"sbomGenerationEnabled": false}`,
		agents: appsv1.DaemonSet{
			ObjectMeta: metav1.ObjectMeta{Generation: 7},
			Status: appsv1.DaemonSetStatus{
				ObservedGeneration: 7, DesiredNumberScheduled: 3, UpdatedNumberScheduled: 3, NumberAvailable: 3,
			},
		},
		lists: []metav1.PartialObjectMetadata{
			list("a", "incomplete"), list("b", "ready"), list("c", "initializing"), list("d", "too-large"), list("e", "incomplete"),
		},
	}
}

func (c *cluster) index(name string) int {
	return slices.IndexFunc(c.lists, func(l metav1.PartialObjectMetadata) bool { return l.Name == name })
}

func (c *cluster) call(_ context.Context, args ...string) ([]byte, error) {
	line := strings.Join(args, " ")
	switch {
	case line == "get -o json configmap node-agent":
		return json.Marshal(corev1.ConfigMap{Data: map[string]string{"config.json": c.config}})
	case line == "get -o json daemonset node-agent":
		return json.Marshal(c.agents)
	case line == "get -o json "+resource:
		return json.Marshal(metav1.PartialObjectMetadataList{Items: c.lists})
	case strings.HasPrefix(line, "get -o json --ignore-not-found "+resource+" "):
		if c.beforeRead != nil {
			c.beforeRead(c)
		}
		if i := c.index(args[len(args)-1]); i >= 0 {
			return json.Marshal(c.lists[i])
		}
		return nil, nil
	case strings.HasPrefix(line, "delete --wait=false "+resource+" "):
		name := args[len(args)-1]
		c.deleted = append(c.deleted, name)
		if !c.keeps {
			c.lists = slices.Delete(c.lists, c.index(name), c.index(name)+1)
		}
		if c.remakes {
			successor := list(name, "ready")
			successor.UID = "new"
			c.lists = append(c.lists, successor)
		}
		return nil, nil
	}
	c.t.Fatalf("unexpected command: kubectl %s", line)
	return nil, nil
}

func TestRun(t *testing.T) {
	for name, tt := range map[string]struct {
		change  func(c *cluster)
		observe bool
		deleted []string
		fails   string
		prints  string
	}{
		"removes only unfinished lists": {deleted: []string{"a", "e"}, prints: "REMOVED a"},
		"accepts a list made again":     {change: func(c *cluster) { c.remakes = true }, deleted: []string{"a", "e"}, prints: "REMOVED e"},
		"observe changes nothing":       {observe: true, prints: "WOULD REMOVE a"},
		"observe reports running agents": {
			observe: true, change: func(c *cluster) { c.config = `{"sbomGenerationEnabled": true}` },
			prints: "WOULD REMOVE a", fails: "still makes",
		},
		"agents still make lists": {change: func(c *cluster) { c.config = `{"sbomGenerationEnabled": true}` }, fails: "still makes"},
		"the setting is missing":  {change: func(c *cluster) { c.config = `{}` }, fails: "still makes"},
		"an agent is outdated":    {change: func(c *cluster) { c.agents.Status.UpdatedNumberScheduled = 2 }, fails: "not every"},
		"an agent is not ready":   {change: func(c *cluster) { c.agents.Status.NumberAvailable = 2 }, fails: "not every"},
		"the rollout is unseen":   {change: func(c *cluster) { c.agents.Generation = 8 }, fails: "not every"},
		"no agents at all":        {change: func(c *cluster) { c.agents.Status = appsv1.DaemonSetStatus{ObservedGeneration: 7} }, fails: "not every"},
		"storage is empty":        {change: func(c *cluster) { c.lists = nil }, fails: "no package lists"},
		"too many": {change: func(c *cluster) {
			for i := range limit {
				c.lists = append(c.lists, list(fmt.Sprintf("x%d", i), "incomplete"))
			}
		}, fails: "expected at most"},
		"finished meanwhile": {change: func(c *cluster) {
			c.beforeRead = func(c *cluster) {
				for i := range c.lists {
					c.lists[i].Annotations[statusKey] = "ready"
				}
			}
		}, prints: "CHANGED, LEFT ALONE a"},
		"replaced meanwhile": {change: func(c *cluster) {
			c.beforeRead = func(c *cluster) {
				for i := range c.lists {
					c.lists[i].UID = "other"
				}
			}
		}, prints: "CHANGED, LEFT ALONE a"},
		"the delete did nothing": {change: func(c *cluster) { c.keeps = true }, deleted: []string{"a"}, fails: "still there"},
	} {
		t.Run(name, func(t *testing.T) {
			c := healthy(t)
			if tt.change != nil {
				tt.change(c)
			}
			var out bytes.Buffer
			err := operation{call: c.call, out: &out}.run(t.Context(), !tt.observe)
			if tt.fails == "" && err != nil || tt.fails != "" && (err == nil || !strings.Contains(err.Error(), tt.fails)) {
				t.Errorf("error = %v, want %q", err, tt.fails)
			}
			if !slices.Equal(c.deleted, tt.deleted) {
				t.Errorf("deleted %v, want %v", c.deleted, tt.deleted)
			}
			if !strings.Contains(out.String(), tt.prints) {
				t.Errorf("output %q does not contain %q", out.String(), tt.prints)
			}
		})
	}
}

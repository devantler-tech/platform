package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
)

const (
	longhornNamespace = "longhorn-system"
	// spareShare is the part of a new server's disk that stays free even if every copy
	// of the old server went there. The alert LonghornDiskSpaceLow starts at the same value.
	spareShare = 0.4
	// copies is how many healthy copies every volume needs on other servers.
	copies = 3
)

var (
	storageNodes = schema.GroupVersionResource{Group: "longhorn.io", Version: "v1beta2", Resource: "nodes"}
	volumes      = schema.GroupVersionResource{Group: "longhorn.io", Version: "v1beta2", Resource: "volumes"}
	replicas     = schema.GroupVersionResource{Group: "longhorn.io", Version: "v1beta2", Resource: "replicas"}
	engines      = schema.GroupVersionResource{Group: "longhorn.io", Version: "v1beta2", Resource: "engines"}
	settings     = schema.GroupVersionResource{Group: "longhorn.io", Version: "v1beta2", Resource: "settings"}
)

func text(item unstructured.Unstructured, fields ...string) string {
	value, _, _ := unstructured.NestedString(item.Object, fields...)
	return value
}

func flag(item unstructured.Unstructured, fields ...string) bool {
	value, _, _ := unstructured.NestedBool(item.Object, fields...)
	return value
}

// number reads a count, which Longhorn writes as a number or as text.
func number(value any) float64 {
	switch value := value.(type) {
	case int64:
		return float64(value)
	case float64:
		return value
	case string:
		parsed, _ := strconv.ParseFloat(value, 64)
		return parsed
	}
	return 0
}

// condition returns the status of one condition in a Longhorn or Kubernetes list.
func condition(list []any, kind string) string {
	for _, raw := range list {
		if entry, ok := raw.(map[string]any); ok && entry["type"] == kind {
			status, _ := entry["status"].(string)
			return status
		}
	}
	return ""
}

func ready(item unstructured.Unstructured) bool {
	list, _, _ := unstructured.NestedSlice(item.Object, "status", "conditions")
	return condition(list, "Ready") == "True"
}

type storage struct {
	nodes, volumes, replicas, engines []unstructured.Unstructured
	// reservable is how much of a disk's size Longhorn may promise to volumes, 3.2 for 320 %.
	reservable float64
}

func (o operation) storage(ctx context.Context) (storage, error) {
	var s storage
	for _, read := range []struct {
		resource schema.GroupVersionResource
		into     *[]unstructured.Unstructured
	}{{storageNodes, &s.nodes}, {volumes, &s.volumes}, {replicas, &s.replicas}, {engines, &s.engines}} {
		list, err := o.kube.Resource(read.resource).Namespace(longhornNamespace).List(ctx, metav1.ListOptions{})
		if err != nil {
			return s, fmt.Errorf("list Longhorn's %s: %w", read.resource.Resource, err)
		}
		if len(list.Items) == 0 {
			return s, fmt.Errorf("the list of Longhorn's %s is empty", read.resource.Resource)
		}
		*read.into = list.Items
	}
	setting, err := o.kube.Resource(settings).Namespace(longhornNamespace).Get(ctx, "storage-over-provisioning-percentage", metav1.GetOptions{})
	if err != nil {
		return s, fmt.Errorf("read how much Longhorn may promise: %w", err)
	}
	percent, err := strconv.ParseFloat(text(*setting, "value"), 64)
	if err != nil || percent <= 0 {
		return s, errors.New("how much Longhorn may promise is unknown")
	}
	s.reservable = percent / 100
	return s, nil
}

func (s storage) node(name string) (unstructured.Unstructured, error) {
	for _, node := range s.nodes {
		if node.GetName() == name {
			return node, nil
		}
	}
	return unstructured.Unstructured{}, errors.New("longhorn does not know this server")
}

// on counts the volume copies on a server, whatever their state.
func (s storage) on(node string) int {
	count := 0
	for _, replica := range s.replicas {
		if text(replica, "spec", "nodeID") == node {
			count++
		}
	}
	return count
}

// healthy requires every volume to be on V2 with all its copies healthy. With a server to
// leave out, only copies on the other servers count. A detached volume reports no health,
// so its copies are judged one by one like all others.
func (s storage) healthy(without string) error {
	up := map[string]bool{}
	for _, node := range s.nodes {
		up[node.GetName()] = ready(node)
	}
	places := map[string]map[string]bool{}
	for _, replica := range s.replicas {
		node := text(replica, "spec", "nodeID")
		if !up[node] || node == without || replica.GetDeletionTimestamp() != nil ||
			text(replica, "spec", "healthyAt") == "" || text(replica, "spec", "failedAt") != "" {
			continue
		}
		volume := text(replica, "spec", "volumeName")
		if places[volume] == nil {
			places[volume] = map[string]bool{}
		}
		places[volume][node] = true
	}
	for _, volume := range s.volumes {
		if text(volume, "spec", "dataEngine") != "v2" {
			return errors.New("a volume does not run on V2")
		}
		// A backup reads from a temporary volume that has one copy and is deleted right after.
		if text(volume, "status", "kubernetesStatus", "namespace") == veleroNamespace {
			continue
		}
		state, robustness := text(volume, "status", "state"), text(volume, "status", "robustness")
		if state != "detached" && (state != "attached" || robustness != "healthy") {
			return errors.New("a volume in use is not healthy")
		}
		if len(places[volume.GetName()]) < copies {
			return fmt.Errorf("a volume has fewer than %d healthy copies on the servers that stay (a temporary volume of a backup has only one)", copies)
		}
	}
	return nil
}

// room requires three new servers that can take copies, each with enough space for all copies
// it could get: free space for what is written, and room to promise their full size.
func (s storage) room(node string) error {
	size := map[string]float64{}
	full := map[string]float64{}
	for _, volume := range s.volumes {
		value, found, _ := unstructured.NestedFieldNoCopy(volume.Object, "status", "actualSize")
		written := fmt.Sprint(value)
		if _, err := strconv.ParseFloat(written, 64); !found || err != nil {
			return errors.New("the size of a volume is unknown")
		}
		size[volume.GetName()] = number(value)
		promised, err := strconv.ParseFloat(text(volume, "spec", "size"), 64)
		if err != nil || promised <= 0 {
			return errors.New("the full size of a volume is unknown")
		}
		full[volume.GetName()] = promised
	}
	holds := map[string]map[string]bool{}
	for _, replica := range s.replicas {
		place := text(replica, "spec", "nodeID")
		if holds[place] == nil {
			holds[place] = map[string]bool{}
		}
		holds[place][text(replica, "spec", "volumeName")] = true
	}
	usable := 0
	for _, server := range s.nodes {
		if !permanentServer.MatchString(server.GetName()) || !ready(server) || !flag(server, "spec", "allowScheduling") {
			continue
		}
		available, total, promisable := s.blockSpace(server)
		if total == 0 {
			continue
		}
		for volume := range holds[node] {
			if !holds[server.GetName()][volume] {
				available -= size[volume]
				promisable -= full[volume]
			}
		}
		if available < spareShare*total {
			return errors.New("a new server has too little free space for the copies it could get")
		}
		if promisable < 0 {
			return errors.New("a new server may not promise enough space for the copies it could get")
		}
		usable++
	}
	if usable < copies {
		return fmt.Errorf("only %d of the new servers can take copies, want %d", usable, copies)
	}
	return nil
}

// blockSpace adds up the V2 disks of a server that Longhorn may use. Longhorn places a copy only
// while the full sizes of all copies on the disk stay below its size without the reserved part,
// times the setting.
func (s storage) blockSpace(server unstructured.Unstructured) (available, total, promisable float64) {
	disks, _, _ := unstructured.NestedMap(server.Object, "spec", "disks")
	for name, raw := range disks {
		disk, _ := raw.(map[string]any)
		if disk["diskType"] != "block" || disk["allowScheduling"] != true {
			continue
		}
		status, _, _ := unstructured.NestedMap(server.Object, "status", "diskStatus", name)
		conditions, _ := status["conditions"].([]any)
		if condition(conditions, "Schedulable") != "True" {
			continue
		}
		available += number(status["storageAvailable"])
		total += number(status["storageMaximum"])
		promisable += (number(status["storageMaximum"])-number(disk["storageReserved"]))*s.reservable - number(status["storageScheduled"])
	}
	return available, total, promisable
}

// empty tells Longhorn to move every copy off the server. Longhorn builds the new copy before
// it removes the old one. The move goes on after this run.
func (o operation) empty(ctx context.Context) error {
	s, err := o.storage(ctx)
	if err != nil {
		return err
	}
	server, err := s.node(o.node)
	if err != nil {
		return err
	}
	if err := s.healthy(""); err != nil {
		return err
	}
	for _, other := range s.nodes {
		if other.GetName() != o.node && flag(other, "spec", "evictionRequested") && s.on(other.GetName()) > 0 {
			return errors.New("another server is being emptied")
		}
	}
	if err := s.room(o.node); err != nil {
		return err
	}
	return o.schedule(ctx, server, false)
}

// keep lets Longhorn use the server again.
func (o operation) keep(ctx context.Context) error {
	s, err := o.storage(ctx)
	if err != nil {
		return err
	}
	server, err := s.node(o.node)
	if err != nil {
		return err
	}
	// A run that was stopped hard may have left a server closed. Then that is what there is to
	// undo, and the last emptied server stays empty.
	for _, name := range s.old() {
		closed := o
		closed.node = name
		if opened, err := closed.open(ctx); err != nil || opened {
			return err
		}
	}
	return o.schedule(ctx, server, true)
}

func (o operation) schedule(ctx context.Context, server unstructured.Unstructured, use bool) error {
	metadata := map[string]any{"uid": server.GetUID()}
	// Emptying is only right for the state that was checked. Using a server again is always
	// right, and Longhorn changes this record all the time while copies move, which would
	// refuse the pause just when it is needed.
	if !use {
		metadata["resourceVersion"] = server.GetResourceVersion()
	}
	patch, err := json.Marshal(map[string]any{
		"metadata": metadata,
		"spec":     map[string]any{"allowScheduling": use, "evictionRequested": !use},
	})
	if err != nil {
		return err
	}
	after, err := o.kube.Resource(storageNodes).Namespace(longhornNamespace).
		Patch(ctx, server.GetName(), types.MergePatchType, patch, metav1.PatchOptions{})
	if err != nil {
		return fmt.Errorf("change Longhorn's use of the server: %w", err)
	}
	if flag(*after, "spec", "allowScheduling") != use || flag(*after, "spec", "evictionRequested") == use {
		return errors.New("longhorn's use of the server did not change")
	}
	return nil
}

// emptied requires that no copy is left on the server and that every volume is complete
// without it.
func (o operation) emptied(ctx context.Context) error {
	s, err := o.storage(ctx)
	if err != nil {
		return err
	}
	server, err := s.node(o.node)
	if err != nil {
		return err
	}
	if flag(server, "spec", "allowScheduling") || !flag(server, "spec", "evictionRequested") {
		return errors.New("the server is not being emptied")
	}
	if left := s.on(o.node); left > 0 {
		return fmt.Errorf("%d copies are still on the server", left)
	}
	return s.healthy(o.node)
}

// serving counts the volumes whose engine still runs on the server.
func (o operation) serving(ctx context.Context) (int, error) {
	s, err := o.storage(ctx)
	if err != nil {
		return 0, err
	}
	count := 0
	for _, engine := range s.engines {
		if text(engine, "spec", "nodeID") == o.node {
			count++
		}
	}
	return count, nil
}

// old lists the servers that leave, in the order in which they do: the V2 pool first,
// because its server has the least room for programs.
func (s storage) old() []string {
	var names []string
	for _, node := range s.nodes {
		if oldServer.MatchString(node.GetName()) {
			names = append(names, node.GetName())
		}
	}
	slices.SortFunc(names, func(a, b string) int {
		return cmp.Or(
			-strings.Compare(oldServer.FindStringSubmatch(a)[1], oldServer.FindStringSubmatch(b)[1]),
			strings.Compare(a, b),
		)
	})
	return names
}

// next returns the first old server that fits, or nothing.
func (s storage) next(fits func(string) bool) string {
	for _, name := range s.old() {
		if fits(name) {
			return name
		}
	}
	return ""
}

// leaving says whether Longhorn was told to move all copies off the server.
func (s storage) leaving(name string) bool {
	node, err := s.node(name)
	return err == nil && !flag(node, "spec", "allowScheduling") && flag(node, "spec", "evictionRequested")
}

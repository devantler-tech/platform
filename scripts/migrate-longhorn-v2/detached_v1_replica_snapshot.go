package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

var detachedReplicaDirectorySuffix = regexp.MustCompile(`^[a-f0-9]+$`)

type detachedV1SnapshotCopy struct {
	Replica, Node benchmarkResource
	Boot, Disk    string
	Path, Image   string
	HealthyAt     string
}

type detachedV1SnapshotLayer struct {
	Name, Created        string
	Size                 uint64
	UserCreated, Removed bool
}

func (c client) readDetachedV1ReplicaSnapshot(ctx context.Context, source detachedV1SourceObjects,
	engines []object, snapshot object, name string) (detachedV1Snapshot, error) {
	replicas, err := c.list(ctx, "replicas.longhorn.io", "longhorn-system")
	if err != nil {
		return detachedV1Snapshot{}, err
	}
	nodes, err := c.list(ctx, "nodes", "")
	if err != nil {
		return detachedV1Snapshot{}, err
	}
	return bindDetachedV1ReplicaSnapshot(source, engines, snapshot, name, replicas, nodes)
}

// A deleting Snapshot is eligible only for a separate, read-only replica
// observation. Its digest identifies candidate copies, never their contents.
func bindDetachedV1ReplicaSnapshot(source detachedV1SourceObjects, engines []object, snapshot object,
	name string, replicas, nodes []object) (detachedV1Snapshot, error) {
	point, _, err := planDetachedV1ReplicaSnapshot(source, engines, snapshot, name, replicas, nodes)
	return point, err
}

func planDetachedV1ReplicaSnapshot(source detachedV1SourceObjects, engines []object, snapshot object,
	name string, replicas, nodes []object) (detachedV1Snapshot, []detachedV1SnapshotCopy, error) {
	point, engine, err := bindDetachedV1SnapshotPoint(source, engines, snapshot, name, true)
	if err != nil {
		return detachedV1Snapshot{}, nil, err
	}
	layers, err := detachedV1SnapshotAncestry(engine, name)
	if err != nil || !absentOrEmptyString(value(source.volume, "spec", "backingImage")) {
		return detachedV1Snapshot{}, nil, errDetachedV1Snapshot
	}
	const (
		api              = "longhorn.io/v1beta2"
		namespace        = "longhorn-system"
		requiredReplicas = 3
	)
	replicaCount, countKnown := nativeObservationUint(value(source.volume, "spec", "numberOfReplicas"))
	nodeByName, nodeErr := indexed(nodes)
	if !countKnown || replicaCount != requiredReplicas || replicas == nil || nodes == nil || nodeErr != nil {
		return detachedV1Snapshot{}, nil, errDetachedV1Snapshot
	}
	volume := text(source.volume, "metadata", "name")
	nodeSeen, diskSeen, replicaSeen := map[string]bool{}, map[string]bool{}, map[string]bool{}
	var copies []detachedV1SnapshotCopy
	for _, replica := range replicas {
		if text(replica, "spec", "volumeName") != volume {
			continue
		}
		nodeName := text(replica, "spec", "nodeID")
		node := nodeByName[nodeName]
		member := benchmarkIdentity(replica)
		boot := text(node, "status", "nodeInfo", "bootID")
		disk := text(replica, "spec", "diskID")
		diskPath := text(replica, "spec", "diskPath")
		directory, named := strings.CutPrefix(text(replica, "spec", "dataDirectoryName"), volume+"-")
		healthyAt := text(replica, "spec", "healthyAt")
		_, healthErr := time.Parse(time.RFC3339Nano, healthyAt)
		if !recoveredNativeObject(replica, api, "Replica", namespace) || !recoveredVolumeOwner(replica, source.volume) ||
			text(replica, "spec", "engineName") != text(engine, "metadata", "name") ||
			text(replica, "spec", "dataEngine") != "v1" || value(replica, "spec", "active") != true ||
			text(replica, "spec", "volumeSize") != strconv.FormatInt(point.Bytes, 10) ||
			text(replica, "spec", "desireState") != "stopped" || text(replica, "status", "currentState") != "stopped" ||
			!falseOrAbsent(value(replica, "status", "started")) || !falseOrAbsent(value(replica, "status", "starting")) ||
			!absentOrEmptyString(value(replica, "status", "instanceManagerName")) ||
			!absentOrEmptyString(value(replica, "spec", "backingImage")) ||
			!absentOrEmptyString(value(replica, "spec", "failedAt")) || healthErr != nil {
			return detachedV1Snapshot{}, nil, errDetachedV1Snapshot
		}
		if !recoveredNativeObject(node, "v1", "Node", "") || !ready(valueObject(node, "status")) ||
			!isolationUID.MatchString(boot) || !isolationUID.MatchString(disk) ||
			!named || !detachedReplicaDirectorySuffix.MatchString(directory) ||
			!strings.HasPrefix(diskPath, "/var/") || path.Clean(diskPath) != diskPath ||
			nodeSeen[nodeName] || diskSeen[disk] || replicaSeen[member.UID] {
			return detachedV1Snapshot{}, nil, errDetachedV1Snapshot
		}
		image := text(replica, "spec", "image")
		if image == "" || image != text(engine, "spec", "image") ||
			!absentOrEmptyString(value(replica, "status", "currentImage")) {
			return detachedV1Snapshot{}, nil, errDetachedV1Snapshot
		}
		nodeSeen[nodeName], diskSeen[disk], replicaSeen[member.UID] = true, true, true
		copies = append(copies, detachedV1SnapshotCopy{
			Replica: member, Node: benchmarkIdentity(node), Boot: boot, Disk: disk,
			Path: path.Join(diskPath, "replicas", volume+"-"+directory), Image: image, HealthyAt: healthyAt,
		})
	}
	if len(copies) != requiredReplicas {
		return detachedV1Snapshot{}, nil, errDetachedV1Snapshot
	}
	sort.Slice(copies, func(i, j int) bool { return copies[i].Replica.UID < copies[j].Replica.UID })
	bound, err := json.Marshal([]any{point.Digest, layers, copies})
	if err != nil {
		return detachedV1Snapshot{}, nil, errDetachedV1Snapshot
	}
	point.Digest = fmt.Sprintf("%x", sha256.Sum256(bound))
	point.Replicas = len(copies)
	point.Layers = len(layers)
	return point, copies, nil
}

// Follow only the selected point's lineage. A removed system snapshot can
// still supply sectors to its child and must stay in the archive binding.
func detachedV1SnapshotAncestry(engine object, name string) ([]detachedV1SnapshotLayer, error) {
	snapshots := valueObject(engine, "status", "snapshots")
	seen := map[string]bool{}
	var layers []detachedV1SnapshotLayer
	var child string
	var childTime time.Time
	for name != "" {
		if seen[name] || (!validDetachedV1SnapshotName(name) && !isolationUID.MatchString(name)) {
			return nil, errDetachedV1Snapshot
		}
		entry := valueObject(snapshots, name)
		parent, parentKnown := value(entry, "parent").(string)
		userCreated, userKnown := value(entry, "usercreated").(bool)
		removed, removedKnown := value(entry, "removed").(bool)
		created := text(entry, "created")
		when, timeErr := time.Parse(time.RFC3339Nano, created)
		rawSize := text(entry, "size")
		size, sizeErr := strconv.ParseUint(rawSize, 10, 64)
		if text(entry, "name") != name || !parentKnown || !userKnown || !removedKnown ||
			timeErr != nil || sizeErr != nil || strconv.FormatUint(size, 10) != rawSize ||
			(child != "" && (when.After(childTime) || value(entry, "children", child) != true)) {
			return nil, errDetachedV1Snapshot
		}
		seen[name] = true
		layers = append(layers, detachedV1SnapshotLayer{Name: name, Created: created, Size: size,
			UserCreated: userCreated, Removed: removed})
		child, childTime, name = name, when, parent
	}
	return layers, nil
}

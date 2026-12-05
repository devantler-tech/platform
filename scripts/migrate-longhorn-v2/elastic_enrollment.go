package main

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/devantler-tech/platform/internal/longhornmigration"
)

const (
	observeElasticEnrollmentOperation = "observe-elastic-v2-enrollment"
	elasticEnrollmentOwner            = "storage.platform.devantler.tech/elastic-enrollment"
)

var errElasticEnrollment = errors.New("the elastic worker and its empty local V2 storage are unverified")

type elasticEnrollmentBinding struct {
	Node, Storage, Provider, NativeBoot string
	RawPartition, EphemeralFilesystem   string
	Disk                                string
}

func verifyElasticEnrollment(target elasticEvacuationTarget, s inventory, servers []object, raw, ephemeral object) (elasticEnrollmentBinding, error) {
	var result elasticEnrollmentBinding
	group := elasticNodeName.FindStringSubmatch(target.Node)
	if len(group) != 3 || target.NodeUID == "" || target.StorageUID == "" || target.BootID == "" || target.Ownership == "" {
		return result, errElasticEnrollment
	}
	nodes, nodeErr := indexed(s.nodes)
	storages, storageErr := indexed(s.storageNodes)
	node, storage := nodes[target.Node], storages[target.Node]
	if nodeErr != nil || storageErr != nil || text(node, "metadata", "uid") != target.NodeUID ||
		text(storage, "metadata", "uid") != target.StorageUID || text(node, "spec", "providerID") != target.ProviderID ||
		text(node, "status", "nodeInfo", "bootID") != target.BootID || !ready(valueObject(node, "status")) ||
		value(node, "metadata", "deletionTimestamp") != nil || value(storage, "metadata", "deletionTimestamp") != nil ||
		text(node, "metadata", "labels", "ksail.io/autoscaled") != "true" ||
		text(node, "metadata", "labels", "node.kubernetes.io/instance-type") != group[2] ||
		text(node, "metadata", "annotations", longhornmigration.ScaleDownDisabled) != "true" ||
		text(node, "metadata", "annotations", elasticEnrollmentOwner) != target.Ownership ||
		text(node, "metadata", "annotations", elasticEvacuationOwner) != "" ||
		text(node, "metadata", "annotations", fenceAnnotation) != "" || value(node, "spec", "unschedulable") == true ||
		text(node, "status", "nodeInfo", "architecture") != "amd64" || !hugepagesReady(node) ||
		value(storage, "spec", "allowScheduling") != false || value(storage, "spec", "evictionRequested") != true {
		return result, errElasticEnrollment
	}
	taints, _ := value(node, "spec", "taints").([]any)
	for _, raw := range taints {
		taint, known := raw.(object)
		if !known || text(taint, "key") == elasticRetirementTaint {
			return result, errElasticEnrollment
		}
	}
	provider, err := bindElasticProviderNodes(nodes, servers)
	if err != nil || !elasticProviderFenced(provider[target.Node], group[1], group[2]) {
		return result, errElasticEnrollment
	}
	rawUUID := strings.ToLower(text(raw, "spec", "partitionUUID"))
	ephemeralUUID := strings.ToLower(text(ephemeral, "spec", "uuid"))
	if verifyEncryptedRawDisk(raw, ephemeral, permanentRawDiskGiB) != nil || !isolationUID.MatchString(rawUUID) ||
		!isolationUID.MatchString(ephemeralUUID) || strings.EqualFold(rawUUID, text(ephemeral, "spec", "partitionUUID")) {
		return result, errElasticEnrollment
	}
	disks := valueObject(storage, "spec", "disks")
	diskStatuses := valueObject(storage, "status", "diskStatus")
	status := valueObject(diskStatuses, "longhorn-v2")
	diskUUID := text(status, "diskUUID")
	if len(disks) != 0 || len(diskStatuses) != 0 {
		if !reviewedBlockDisks(disks) || len(diskStatuses) != 1 || !isolationUID.MatchString(diskUUID) ||
			value(status, "storageScheduled") != float64(0) || !absentOrEmptyMap(value(status, "scheduledReplica")) {
			return result, errElasticEnrollment
		}
	}
	for _, objects := range [][]object{s.volumes, s.engines, s.replicas} {
		if _, err := indexed(objects); err != nil {
			return result, errElasticEnrollment
		}
		for _, item := range objects {
			if text(item, "spec", "dataEngine") != "v2" {
				return result, errElasticEnrollment
			}
		}
	}
	for _, item := range s.replicas {
		if text(item, "spec", "nodeID") == target.Node || diskUUID != "" && text(item, "spec", "diskID") == diskUUID {
			return result, errElasticEnrollment
		}
	}
	if _, err := indexed(s.orphans); err != nil || s.orphans == nil {
		return result, errElasticEnrollment
	}
	for _, orphan := range s.orphans {
		if name := text(orphan, "spec", "nodeID"); name == "" || name == target.Node {
			return result, errElasticEnrollment
		}
	}
	if err := verifyRedundancy(s); err != nil {
		return result, err
	}
	return elasticEnrollmentBinding{
		Node: target.NodeUID, Storage: target.StorageUID, Provider: target.ProviderID, NativeBoot: target.BootID,
		RawPartition: rawUUID, EphemeralFilesystem: ephemeralUUID, Disk: diskUUID,
	}, nil
}

func runElasticEnrollmentObservation(ctx context.Context, target elasticEvacuationTarget, source, token string) error {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Minute)
	defer cancel()
	c := client{context: "admin@prod", run: elasticEnrollmentReadCommand}
	read := func() (elasticEnrollmentBinding, error) {
		for name, desired := range map[string]string{"v1-data-engine": "false", "v2-data-engine": "true"} {
			setting, err := c.get(ctx, "settings.longhorn.io", "longhorn-system", name, false)
			if err != nil || text(setting, "metadata", "name") != name || text(setting, "value") != desired {
				return elasticEnrollmentBinding{}, errElasticEnrollment
			}
		}
		s, err := c.snapshot(ctx)
		if err != nil {
			return elasticEnrollmentBinding{}, err
		}
		nodes, err := indexed(s.nodes)
		if err != nil {
			return elasticEnrollmentBinding{}, err
		}
		node := nodes[target.Node]
		address, err := workerPrivateAddress(node)
		if err != nil || c.verifyHost(ctx, address, node) != nil {
			return elasticEnrollmentBinding{}, errElasticEnrollment
		}
		raw, rawErr := c.talosVolume(ctx, address, "r-longhorn")
		ephemeral, ephemeralErr := c.talosVolume(ctx, address, "EPHEMERAL")
		if rawErr != nil || ephemeralErr != nil {
			return elasticEnrollmentBinding{}, errElasticEnrollment
		}
		reader, closeReader, err := newInventoryReader(ctx, address)
		if err != nil {
			return elasticEnrollmentBinding{}, err
		}
		boot, bootErr := reader.BootID(ctx)
		closeErr := closeReader()
		if bootErr != nil || closeErr != nil || boot != target.BootID {
			return elasticEnrollmentBinding{}, errElasticEnrollment
		}
		ephemeralUUID, err := recoveredEphemeralUUID(ctx, address, ephemeral, newInventoryReader)
		if err != nil {
			return elasticEnrollmentBinding{}, err
		}
		valueObject(ephemeral, "spec")["uuid"] = ephemeralUUID
		servers, err := readElasticProviderServers(ctx, nil, token, s.nodes)
		if err != nil {
			return elasticEnrollmentBinding{}, err
		}
		return verifyElasticEnrollment(target, s, servers, raw, ephemeral)
	}
	if err := sourceCurrent(ctx, c.run, source); err != nil {
		return err
	}
	before, err := read()
	if err != nil {
		return err
	}
	after, err := read()
	if err != nil || before != after || !commandContextActive(ctx) {
		return errElasticEnrollment
	}
	return sourceCurrent(ctx, c.run, source)
}

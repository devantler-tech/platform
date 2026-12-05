package main

import (
	"context"
	"errors"
	"slices"
	"strconv"
)

const fleetDMHetznerTopology = "csi.hetzner.cloud/location"

var errFleetDMCopyPlacement = errors.New("the original FleetDM staging node cannot mount both retained claims")

func validFleetDMCopyTopology(name string, node, csi, pv, provider object) bool {
	server, known := openBaoServerID(node)
	location := text(provider, "location", "name")
	if !known || location == "" || !recoveredNativeObject(node, "v1", "Node", "") ||
		text(node, "metadata", "name") != name || text(node, "metadata", "labels", "kubernetes.io/hostname") != name ||
		text(node, "metadata", "labels", fleetDMHetznerTopology) != location ||
		!ready(valueObject(node, "status")) || value(node, "spec", "unschedulable") == true ||
		!recoveredNativeObject(csi, "storage.k8s.io/v1", "CSINode", "") || text(csi, "metadata", "name") != name {
		return false
	}
	owners, _ := value(csi, "metadata", "ownerReferences").([]any)
	if len(owners) != 1 {
		return false
	}
	owner, _ := owners[0].(object)
	if text(owner, "apiVersion") != "v1" || text(owner, "uid") != text(node, "metadata", "uid") ||
		text(owner, "kind") != "Node" || text(owner, "name") != name {
		return false
	}
	terms, _ := value(pv, "spec", "nodeAffinity", "required", "nodeSelectorTerms").([]any)
	if len(terms) != 1 {
		return false
	}
	term, _ := terms[0].(object)
	requirements, _ := value(term, "matchExpressions").([]any)
	if len(requirements) != 1 || value(term, "matchFields") != nil {
		return false
	}
	requirement, _ := requirements[0].(object)
	locations, _ := value(requirement, "values").([]any)
	if text(requirement, "key") != fleetDMHetznerTopology || text(requirement, "operator") != "In" ||
		!slices.Equal(locations, []any{location}) {
		return false
	}
	drivers, _ := value(csi, "spec", "drivers").([]any)
	hcloud, longhorn := 0, 0
	for _, entry := range drivers {
		driver, _ := entry.(object)
		switch text(driver, "name") {
		case hetznerCSIDriver:
			keys, _ := value(driver, "topologyKeys").([]any)
			if text(driver, "nodeID") != strconv.FormatInt(server, 10) || !slices.Equal(keys, []any{fleetDMHetznerTopology}) {
				return false
			}
			hcloud++
		case "driver.longhorn.io":
			if text(driver, "nodeID") != name {
				return false
			}
			longhorn++
		}
	}
	return hcloud == 1 && longhorn == 1
}

func fleetDMProviderAttachmentAvailable(csi object, name string, attachments []object) bool {
	var limit uint64
	drivers, _ := value(csi, "spec", "drivers").([]any)
	for _, entry := range drivers {
		driver, _ := entry.(object)
		if text(driver, "name") == hetznerCSIDriver {
			limit, _ = nativeObservationUint(value(driver, "allocatable", "count"))
		}
	}
	var used uint64
	for _, attachment := range attachments {
		if text(attachment, "spec", "nodeName") == name && text(attachment, "spec", "attacher") == hetznerCSIDriver {
			used++
		}
	}
	return used < limit
}

func (c client) qualifyFleetDMCopyNode(ctx context.Context, witness fleetDMMySQLCutoverSource, run, source string) (benchmarkResource, error) {
	var none benchmarkResource
	if c.context != "admin@prod" || c.readProviderVolume == nil || !witness.Stage.matchesCutoverVolume(witness.Original.Volume) {
		return none, errFleetDMCopyPlacement
	}
	name := witness.Stage.Node
	node, err := c.get(ctx, "node", "", name, false)
	if err != nil {
		return none, err
	}
	csi, err := c.get(ctx, "csinode", "", name, false)
	if err != nil {
		return none, err
	}
	record := fleetDMCutoverRecord{Witness: witness}
	original, _ := fleetDMRetainedClaims(record)
	pv, err := c.get(ctx, "persistentvolume", "", original.pv.Name, false)
	if err != nil || !original.matchesPV(pv) || text(pv, "status", "phase") != "Bound" {
		return none, errors.Join(err, errFleetDMCopyPlacement)
	}
	disk, err := c.readProviderVolume(ctx, original.handle)
	if err != nil || !original.matchesProviderIdentity(disk) || !validFleetDMCopyTopology(name, node, csi, pv, disk) {
		return none, errors.Join(err, errFleetDMCopyPlacement)
	}
	attachments, err := c.list(ctx, "volumeattachments.storage.k8s.io", "")
	if err != nil || !fleetDMProviderAttachmentAvailable(csi, name, attachments) {
		return none, errors.Join(err, errFleetDMCopyPlacement)
	}
	// Qualify current V2 clients and registered disks without reserving any new capacity.
	activation := temporaryV2Activation{c: c, source: source, owner: run, pools: c.inventoryPools}
	if _, err := activation.observeRecoveryStorage(ctx, nil); err != nil {
		return none, err
	}
	return benchmarkIdentity(node), nil
}

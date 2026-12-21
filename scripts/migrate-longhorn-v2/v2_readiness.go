package main

import (
	"errors"
	"strings"
)

// verifyV2Runtime requires ready SPDK clients on every worker and three
// independent raw disks on the temporary workers. The original workers retain
// the V1 replicas throughout the disposable recovery proof.
func verifyV2Runtime(s inventory, managers []object, pools map[string]migrationPool, expectedManagerImage string) error {
	if expectedManagerImage == "" || strings.TrimSpace(expectedManagerImage) != expectedManagerImage {
		return errors.New("the reviewed instance-manager image is unresolved")
	}
	if err := verifyMigrationCapacity(s.nodes, pools); err != nil {
		return err
	}
	if err := verifyRedundancy(s); err != nil {
		return err
	}
	nodes, err := indexed(s.nodes)
	if err != nil {
		return err
	}
	storage, err := indexed(s.storageNodes)
	if err != nil {
		return err
	}
	if _, err = indexed(managers); err != nil {
		return err
	}
	workers, raw := map[string]bool{}, map[string]string{}
	for name, n := range nodes {
		if strings.HasPrefix(name, "prod-control-plane-") {
			continue
		}
		if value(n, "spec", "unschedulable") == true || text(n, "status", "allocatable", "cpu") != "8" {
			return errors.New("V2 migration workers must be schedulable with eight allocatable CPUs")
		}
		workers[name] = true
		role := text(n, "metadata", "labels", migrationPoolLabel)
		if _, temporary := pools[role]; temporary {
			raw[name] = temporaryRawID("temporary-" + role + "-1")
		}
	}
	if len(workers) != 6 || len(raw) != 3 {
		return errors.New("V2 canary storage and client roster is incomplete")
	}
	if s.reserve != nil && raw[s.reserve.Node] != temporaryRawID(temporaryReserveSelection) {
		return errors.New("the bound reserve is outside the retained-layout worker")
	}
	for name, extra := range s.attached {
		if name != extra.Node || extra.DiskName != temporaryAttachedDiskName ||
			attachedTemporaryPoolRole(extra.Selection) != "v1" || raw[name] != temporaryRawID(extra.Selection) ||
			text(nodes[name], "metadata", "labels", migrationPoolLabel) != "v1" {
			return errors.New("an attached disk is outside its enrolled storage worker")
		}
	}
	diskIDs := map[string]bool{}
	for name, rawID := range raw {
		lh := storage[name]
		status, _ := value(lh, "status").(object)
		diskStatus, _ := value(lh, "status", "diskStatus").(object)
		disk, _ := diskStatus["longhorn-v2"].(object)
		id := text(disk, "diskUUID")
		spec := valueObject(lh, "spec", "disks")
		if !reviewedBlockDisk(spec["longhorn-v2"], blockDisksFor(rawID)["longhorn-v2"].(object)) ||
			value(lh, "spec", "allowScheduling") != true || value(lh, "spec", "evictionRequested") != false ||
			!ready(status) || !ready(disk) || id == "" || diskIDs[id] {
			return errors.New("three distinct ready canonical raw disks are not proven")
		}
		if !noInstanceManagerCPUOverride(lh) {
			return errors.New("a node CPU override supersedes the reviewed V2 reservation")
		}
		diskIDs[id] = true
		if extra := s.additionalRecoveryDisk(name); extra != nil {
			if err := verifyAdditionalRuntimeDisk(*extra, lh, disk, spec, diskStatus, diskIDs); err != nil {
				return err
			}
			if value(spec, extra.DiskName, "allowScheduling") == false &&
				!disabledAdditionalDiskReplicasMatch(*extra, valueObject(diskStatus, extra.DiskName), s.replicas) {
				return errors.New("a disabled additional disk has unverified replica accounting")
			}
			diskIDs[extra.DiskUUID] = true
			continue
		}
		if len(spec) != 1 || len(diskStatus) != 1 {
			return errors.New("an additional raw disk lacks a verified binding")
		}
	}
	return verifyV2ClientPods(s, managers, workers, expectedManagerImage)
}

func verifyAdditionalRuntimeDisk(binding cnpgRecoveryDiskBinding, storage, primary, specs, statuses object, diskIDs map[string]bool) error {
	status := valueObject(statuses, binding.DiskName)
	rawID, _, valid := recoveryAdditionalDiskLayout(binding)
	if !valid || binding.Node != text(storage, "metadata", "name") || binding.NodeUID != text(storage, "metadata", "uid") ||
		len(specs) != 2 || len(statuses) != 2 || !reviewedAdditionalRecoveryDisk(specs[binding.DiskName], rawID) ||
		binding.DiskUUID == "" || diskIDs[binding.DiskUUID] ||
		text(status, "diskUUID") != binding.DiskUUID || text(status, "diskPath") != text(blockDisksFor(rawID), "longhorn-v2", "path") ||
		text(status, "diskType") != "block" || text(status, "diskDriver") != "aio" ||
		binding.InstanceManager == "" || text(primary, "instanceManagerName") != binding.InstanceManager ||
		text(status, "instanceManagerName") != binding.InstanceManager || !ready(status) {
		return errors.New("an additional recovery disk or its native identity changed")
	}
	return nil
}

func noInstanceManagerCPUOverride(node object) bool {
	override := value(node, "spec", "instanceManagerCPURequest")
	return override == nil || override == float64(0)
}

// verifyV2Clients qualifies the effective clients before any raw disk is
// registered, independently of the later three-disk readiness requirement.
func verifyV2Clients(s inventory, managers []object, pools map[string]migrationPool, expectedManagerImage string) error {
	if err := verifyMigrationCapacity(s.nodes, pools); err != nil {
		return err
	}
	nodes, err := indexed(s.nodes)
	if err != nil {
		return err
	}
	workers := map[string]bool{}
	for name, node := range nodes {
		if strings.HasPrefix(name, "prod-control-plane-") {
			continue
		}
		if value(node, "spec", "unschedulable") == true || text(node, "status", "allocatable", "cpu") != "8" {
			return errors.New("V2 migration workers must be schedulable with eight allocatable CPUs")
		}
		workers[name] = true
	}
	if len(workers) != 6 {
		return errors.New("V2 client roster is incomplete")
	}
	return verifyV2ClientPods(s, managers, workers, expectedManagerImage)
}

func matchesV2ManagerImage(image, expected string) bool {
	return image == expected || expected == runtimeStockImage && image == strings.TrimPrefix(runtimeStockImage, "docker.io/")
}

// verifyV2ClientPods binds each client to its controller and reviewed image,
// reservations, reactor arguments and isolation on the already checked roster.
func verifyV2ClientPods(s inventory, managers []object, workers map[string]bool, expectedManagerImage string) error {
	if expectedManagerImage == "" || strings.TrimSpace(expectedManagerImage) != expectedManagerImage {
		return errors.New("the reviewed instance-manager image is unresolved")
	}
	if _, err := indexed(managers); err != nil {
		return err
	}
	pods := map[string]object{}
	for _, p := range s.pods {
		if text(p, "metadata", "namespace") != "longhorn-system" {
			continue
		}
		name := text(p, "metadata", "name")
		if pods[name] != nil {
			return errors.New("instance-manager pod inventory is duplicated")
		}
		pods[name] = p
	}
	seen := map[string]bool{}
	for _, im := range managers {
		if text(im, "spec", "dataEngine") == "v1" {
			continue
		}
		if text(im, "spec", "dataEngine") != "v2" {
			return errors.New("an instance manager has an unrecognized data engine")
		}
		node := text(im, "spec", "nodeID")
		if !workers[node] || seen[node] || text(im, "spec", "type") != "aio" || value(im, "metadata", "deletionTimestamp") != nil ||
			text(im, "status", "currentState") != "running" || text(im, "metadata", "namespace") != "longhorn-system" {
			return errors.New("V2 instance managers do not match the ready worker roster")
		}
		p := pods[text(im, "metadata", "name")]
		status, _ := value(p, "status").(object)
		if text(p, "metadata", "uid") == "" || value(p, "metadata", "deletionTimestamp") != nil || text(p, "spec", "nodeName") != node || text(p, "status", "phase") != "Running" || !ready(status) {
			return errors.New("V2 instance-manager pod is missing, misplaced or unready")
		}
		owned := false
		refs, _ := value(p, "metadata", "ownerReferences").([]any)
		for _, ref := range refs {
			r, _ := ref.(object)
			if text(r, "apiVersion") == "longhorn.io/v1beta2" && text(r, "kind") == "InstanceManager" && text(r, "name") == text(im, "metadata", "name") && text(r, "uid") == text(im, "metadata", "uid") && value(r, "controller") == true {
				owned = true
			}
		}
		containers, _ := value(p, "spec", "containers").([]any)
		if !owned || len(containers) != 1 {
			return errors.New("V2 instance-manager workload ownership is unproven")
		}
		container, _ := containers[0].(object)
		if command := value(container, "command"); command != nil {
			items, ok := command.([]any)
			if !ok || len(items) != 0 {
				return errors.New("V2 workload overrides the reviewed image entrypoint")
			}
		}
		if text(container, "name") != "instance-manager" ||
			!matchesV2ManagerImage(text(container, "image"), expectedManagerImage) ||
			!matchesV2ManagerImage(text(im, "spec", "image"), expectedManagerImage) {
			return errors.New("V2 instance-manager image differs from the reviewed reference")
		}
		cpu := text(container, "resources", "requests", "cpu")
		cpuLimit := text(container, "resources", "limits", "cpu")
		hugepages := text(container, "resources", "limits", "hugepages-2Mi")
		if (cpu != "2" && cpu != "2000m") || (cpuLimit != "4" && cpuLimit != "4000m") || (hugepages != "2Gi" && hugepages != "2048Mi") {
			return errors.New("V2 workload lacks its effective two-core and two-GiB huge-page reservation")
		}
		args, _ := value(container, "args").([]any)
		if len(args) == 0 || args[0] != "start-spdk-tgt" {
			return errors.New("V2 workload does not launch the reviewed SPDK target wrapper")
		}
		flags := map[string]int{}
		positions := map[string]int{}
		for i, arg := range args {
			a, ok := arg.(string)
			if !ok {
				return errors.New("V2 workload arguments are malformed")
			}
			for _, flag := range []string{"-m", "-c", "--spdk-cpumask", "--spdk-core-number", "--spdk-memory-size", "--longhorn-control-path", "--enable-spdk", "--spdk-enabled", "--enable-irq-affinity", "--enable-workqueue-affinity", "--enable-rps", "--spdk-no-hugepage", "--spdk-interrupt-mode"} {
				if strings.HasPrefix(a, flag+"=") {
					return errors.New("V2 workload overrides a reviewed flag using an assignment")
				}
			}
			flags[a]++
			positions[a] = i
		}
		paired := func(flag, expected string) bool {
			count := 0
			for i, arg := range args {
				if arg == flag {
					if i+1 >= len(args) || args[i+1] != expected {
						return false
					}
					count++
				}
			}
			return count == 1
		}
		if !paired("--spdk-cpumask", "0x3") || !paired("--spdk-core-number", "0") || !paired("--spdk-memory-size", "2048") ||
			!paired("--longhorn-control-path", "/var/lib/longhorn") || flags["-m"] != 0 || flags["-c"] != 0 ||
			flags["start-spdk-tgt"] != 1 || flags["daemon"] != 1 || flags["--enable-spdk"] != 1 || flags["--spdk-enabled"] != 1 ||
			positions["--enable-spdk"] >= positions["daemon"] || positions["--spdk-enabled"] <= positions["daemon"] ||
			flags["--enable-irq-affinity"] != 1 || flags["--enable-workqueue-affinity"] != 1 || flags["--enable-rps"] != 1 || flags["--spdk-no-hugepage"] != 0 || flags["--spdk-interrupt-mode"] != 0 {
			return errors.New("V2 workload has not adopted the reviewed polling reactors, huge pages and CPU isolation")
		}
		seen[node] = true
	}
	if len(seen) != len(workers) {
		return errors.New("V2 volume clients are not ready on every worker")
	}
	return nil
}

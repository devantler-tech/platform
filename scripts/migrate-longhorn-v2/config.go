package main

import "errors"

const permanentRawDiskGiB = 96

func verifyDesiredLayout(raw, ephemeral object) error {
	return verifyRawDiskConfig(raw, ephemeral, permanentRawDiskGiB, permanentRawDiskGiB+8, true)
}

func verifyRawDiskConfig(raw, ephemeral object, rawGiB, ephemeralMaxGiB uint64, negativeMax bool) error {
	if text(raw, "metadata", "id") != "r-longhorn" || text(ephemeral, "metadata", "id") != "EPHEMERAL" {
		return errors.New("the expected Talos volume configurations are missing")
	}
	for _, volume := range []object{raw, ephemeral} {
		if err := verifyEncryptedPartitionConfig(volume); err != nil {
			return err
		}
	}
	ephemeralNegative := value(ephemeral, "spec", "provisioning", "partitionSpec", "negativeMaxSize")
	if ephemeralNegative != nil && ephemeralNegative != false && ephemeralNegative != true {
		return errors.New("talos has not reported the reviewed partition sizing")
	}
	if value(raw, "spec", "provisioning", "partitionSpec", "minSize") != float64(rawGiB<<30) ||
		value(raw, "spec", "provisioning", "partitionSpec", "maxSize") != float64(rawGiB<<30) ||
		value(raw, "spec", "provisioning", "partitionSpec", "negativeMaxSize") == true ||
		value(ephemeral, "spec", "provisioning", "partitionSpec", "minSize") != float64(40*1024*1024*1024) ||
		value(ephemeral, "spec", "provisioning", "partitionSpec", "maxSize") != float64(ephemeralMaxGiB<<30) ||
		(ephemeralNegative == true) != negativeMax {
		return errors.New("talos has not reserved the reviewed raw-disk capacity")
	}
	return nil
}

func verifyEncryptedPartitionConfig(volume object) error {
	if text(volume, "spec", "provisioning", "diskSelector", "match") != "system_disk" {
		return errors.New("talos has not loaded the reviewed local-disk layout")
	}
	return verifyStateLockedPartitionConfig(volume)
}

func verifyStateLockedPartitionConfig(volume object) error {
	if text(volume, "spec", "type") != "partition" || value(volume, "spec", "provisioning", "partitionSpec", "grow") != false ||
		text(volume, "spec", "encryption", "provider") != "luks2" {
		return errors.New("talos has not loaded the reviewed encrypted partition")
	}
	if relative := value(volume, "spec", "provisioning", "partitionSpec", "relativeMaxSize"); relative != nil && relative != float64(0) {
		return errors.New("relative partition sizing is outside this migration")
	}
	keys, ok := value(volume, "spec", "encryption", "keys").([]any)
	if !ok || len(keys) != 1 {
		return errors.New("talos encryption keys differ from the reviewed layout")
	}
	key, ok := keys[0].(map[string]any)
	if !ok || text(key, "type") != "nodeID" || value(key, "slot") != float64(0) || value(key, "lockToState") != true {
		return errors.New("talos encryption is not locked to the existing state partition")
	}
	return nil
}

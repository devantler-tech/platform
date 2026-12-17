package main

import (
	"context"
	"errors"
	"maps"
)

var errCorootApplicationCopySpace = errors.New("the Coroot application source does not have verified filesystem usage")

func corootApplicationSourceMount(member corootApplicationMember, pods []object) (providerPodMount, error) {
	claim := member.Source
	if claim.RequestedBytes != 2*recoveryGiB {
		return providerPodMount{}, errCorootApplicationCopySpace
	}
	// Both the bound PV and its provider volume are verified as 10 GiB.
	// The smaller requested capacity cannot bound the mounted filesystem.
	claim.RequestedBytes = 10 * recoveryGiB
	mounts, err := selectProviderPodMounts([]providerVolumeClaim{claim}, pods)
	if err != nil || len(mounts) != 1 || mounts[0].PodUID != member.Pod.UID ||
		mounts[0].Pod != member.Pod.Name || mounts[0].Namespace != member.Pod.Namespace ||
		mounts[0].Node != member.Node.Name || mounts[0].Volume != "data" {
		return providerPodMount{}, errors.Join(err, errCorootApplicationCopySpace)
	}
	return mounts[0], nil
}

func readCorootApplicationSourceUsed(ctx context.Context, c client, api providerTalosMountAPI,
	sources corootApplicationSources, ordinal int) (uint64, error) {
	if c.context != "admin@prod" || c.readProviderVolume == nil || api == nil || ordinal < 0 || ordinal >= len(sources.Members) {
		return 0, errCorootApplicationCopySpace
	}
	member, err := readCorootApplicationMember(ctx, c, sources, ordinal)
	if err != nil || member != sources.Members[ordinal] {
		return 0, errors.Join(err, errCorootApplicationCopySpace)
	}
	pods, err := c.list(ctx, "pods", corootApplicationNamespace)
	if err != nil {
		return 0, err
	}
	mount, err := corootApplicationSourceMount(member, pods)
	if err != nil {
		return 0, err
	}
	epoch, err := readProviderStatsEpoch(ctx, c, member.Node.Name)
	if err != nil || epoch.UID != member.Node.UID || epoch.BootID != member.BootID || epoch.ProviderID != member.ProviderID {
		return 0, errors.Join(err, errCorootApplicationCopySpace)
	}
	devices, err := readProviderDevices(ctx, c, epoch.Address)
	if err != nil {
		return 0, err
	}
	usage, err := readProviderMounts(ctx, api, epoch.Address, []providerPodMount{mount}, devices)
	if err != nil || usage[member.Source.ClaimUID] == 0 {
		return 0, errors.Join(err, errCorootApplicationCopySpace)
	}
	afterDevices, err := readProviderDevices(ctx, c, epoch.Address)
	if err != nil || !maps.Equal(devices, afterDevices) {
		return 0, errors.Join(err, errCorootApplicationCopySpace)
	}
	after, err := readCorootApplicationMember(ctx, c, sources, ordinal)
	if err != nil || after != member {
		return 0, errors.Join(err, errCorootApplicationCopySpace)
	}
	pods, err = c.list(ctx, "pods", corootApplicationNamespace)
	if err != nil {
		return 0, err
	}
	afterMount, err := corootApplicationSourceMount(after, pods)
	if err != nil || afterMount != mount {
		return 0, errors.Join(err, errCorootApplicationCopySpace)
	}
	return usage[member.Source.ClaimUID], nil
}

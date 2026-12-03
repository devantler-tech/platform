package main

import (
	"context"
	"errors"
	"slices"
)

func observeElasticEvacuation(ctx context.Context, c client, target elasticEvacuationTarget,
	readServers func(context.Context, []object) ([]object, error)) error {
	unverified := errors.New("the complete elastic evacuation inventory is unverified")
	if !elasticNodeName.MatchString(target.Node) || readServers == nil {
		return unverified
	}
	fences, err := readElasticPlacementFences(ctx, c, target)
	if err != nil {
		return err
	}
	storage, err := c.snapshot(ctx)
	if err != nil {
		return unverified
	}
	e := elasticEvacuation{Target: target, Storage: storage}
	for _, read := range []struct {
		kind, namespace string
		destination     *[]object
	}{
		{"enginefrontends.longhorn.io", "longhorn-system", &e.Frontends},
		{"shards.longhorn.io", "longhorn-system", &e.Shards},
		{"shardgroups.longhorn.io", "longhorn-system", &e.ShardGroups},
		{"volumeattachments.longhorn.io", "longhorn-system", &e.LonghornAttachments},
		{"volumeattachments.storage.k8s.io", "", &e.CSIAttachments},
		{"instancemanagers.longhorn.io", "longhorn-system", &e.InstanceManagers},
		{"daemonsets", "*", &e.DaemonSets},
		{"services", "*", &e.Services},
		{"endpointslices.discovery.k8s.io", "*", &e.EndpointSlices},
	} {
		*read.destination, err = c.list(ctx, read.kind, read.namespace)
		if err != nil {
			return unverified
		}
	}
	e.Servers, err = readServers(ctx, storage.nodes)
	if err != nil {
		return unverified
	}
	if err := verifyElasticEvacuation(e); err != nil {
		return err
	}
	for _, fenced := range []struct {
		kind, namespace string
		snapshot        []object
	}{
		{"node", "", storage.nodes},
		{"nodes.longhorn.io", "longhorn-system", storage.storageNodes},
	} {
		objects, err := indexed(fenced.snapshot)
		if err != nil {
			return unverified
		}
		prior := objects[target.Node]
		current, err := c.get(ctx, fenced.kind, fenced.namespace, target.Node, false)
		version := text(prior, "metadata", "resourceVersion")
		if err != nil || benchmarkIdentity(prior) != benchmarkIdentity(current) ||
			version == "" || text(current, "metadata", "resourceVersion") != version {
			return errors.New("the fenced elastic worker changed during the evacuation read")
		}
	}
	currentFences, err := readElasticPlacementFences(ctx, c, target)
	if err != nil || !slices.Equal(fences, currentFences) {
		return errElasticPlacementFence
	}
	e.Servers, err = readServers(ctx, storage.nodes)
	if err != nil {
		return unverified
	}
	return verifyElasticEvacuation(e)
}

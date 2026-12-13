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
	before, err := readElasticEvacuationInventory(ctx, c, target, readServers)
	if err != nil {
		return err
	}
	if err := verifyElasticEvacuation(before); err != nil {
		return err
	}
	current, err := readElasticEvacuationInventory(ctx, c, target, readServers)
	if err != nil {
		return err
	}
	for _, fenced := range []struct {
		kind, namespace string
		before, after   []object
	}{
		{"node", "", before.Storage.nodes, current.Storage.nodes},
		{"nodes.longhorn.io", "longhorn-system", before.Storage.storageNodes, current.Storage.storageNodes},
	} {
		original, originalErr := indexed(fenced.before)
		latest, latestErr := indexed(fenced.after)
		if originalErr != nil || latestErr != nil || !sameElasticResourceVersion(original[target.Node], latest[target.Node]) {
			return errors.New("the fenced elastic worker changed during the evacuation read")
		}
		last, err := c.get(ctx, fenced.kind, fenced.namespace, target.Node, false)
		if err != nil || !sameElasticResourceVersion(latest[target.Node], last) {
			return errors.New("the fenced elastic worker changed during the evacuation read")
		}
	}
	currentFences, err := readElasticPlacementFences(ctx, c, target)
	if err != nil || !slices.Equal(fences, currentFences) {
		return errElasticPlacementFence
	}
	return verifyElasticEvacuation(current)
}

func readElasticEvacuationInventory(ctx context.Context, c client, target elasticEvacuationTarget,
	readServers func(context.Context, []object) ([]object, error)) (elasticEvacuation, error) {
	unverified := errors.New("the complete elastic evacuation inventory is unverified")
	storage, err := c.snapshot(ctx)
	if err != nil {
		return elasticEvacuation{}, unverified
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
			return elasticEvacuation{}, unverified
		}
	}
	e.Servers, err = readServers(ctx, storage.nodes)
	if err != nil {
		return elasticEvacuation{}, unverified
	}
	return e, nil
}

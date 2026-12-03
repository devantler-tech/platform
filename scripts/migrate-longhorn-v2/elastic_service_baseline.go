package main

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"
)

const (
	recordElasticServiceBaselineOperation = "record-elastic-v2-service-baseline"
	elasticServiceBaselinePath            = "/metadata/annotations/storage.platform.devantler.tech~1elastic-service-baseline"
)

type elasticServiceBaselineObservation struct {
	Node, Storage object
	Fences        []elasticPlacementFenceReadback
	Evacuation    elasticEvacuation
	Nodes         map[string]object
}

func runElasticServiceBaseline(ctx context.Context, target elasticEvacuationTarget, source, token string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Minute)
	defer cancel()
	c := client{context: "admin@prod", run: func(ctx context.Context, input []byte, program string, args ...string) ([]byte, error) {
		if input == nil {
			return elasticEvacuationReadCommand(ctx, input, program, args...)
		}
		if !elasticBaselinePatchAllowed(target, input, program, args) {
			return nil, errElasticServiceContinuity
		}
		return execute(ctx, input, program, args...)
	}}
	return recordElasticServiceBaseline(ctx, c, target, source, func(ctx context.Context, nodes []object) ([]object, error) {
		return readElasticProviderServers(ctx, nil, token, nodes)
	})
}

func recordElasticServiceBaseline(ctx context.Context, c client, target elasticEvacuationTarget, source string,
	readServers func(context.Context, []object) ([]object, error)) (bool, error) {
	if c.context != "admin@prod" || readServers == nil || !elasticNodeName.MatchString(target.Node) {
		return false, errElasticServiceContinuity
	}
	if err := sourceCurrent(ctx, c.run, source); err != nil {
		return false, err
	}
	before, err := readElasticServiceBaselineObservation(ctx, c, target, readServers)
	if err != nil {
		return false, err
	}
	after, err := readElasticServiceBaselineObservation(ctx, c, target, readServers)
	if err != nil {
		return false, err
	}
	if !slices.Equal(before.Fences, after.Fences) || !sameElasticBaselineResource(before.Node, after.Node) ||
		!sameElasticBaselineResource(before.Storage, after.Storage) {
		return false, errElasticServiceContinuity
	}
	if text(after.Node, "metadata", "annotations", elasticServiceBaselineAnnotation) != "" {
		if err := verifyElasticServiceEndpoints(before.Evacuation, before.Nodes); err != nil {
			return false, err
		}
		if err := verifyElasticServiceEndpoints(after.Evacuation, after.Nodes); err != nil {
			return false, err
		}
		return false, sourceCurrent(ctx, c.run, source)
	}
	first, err := captureElasticServiceBaseline(before.Evacuation, before.Nodes)
	if err != nil {
		return false, err
	}
	matching, err := captureElasticServiceBaseline(after.Evacuation, after.Nodes)
	if err != nil || matching != first {
		return false, errors.Join(err, errElasticServiceContinuity)
	}
	if err := sourceCurrent(ctx, c.run, source); err != nil {
		return false, err
	}
	writeErr := c.patch(ctx, "node", "", after.Node, object{"op": "add", "path": elasticServiceBaselinePath, "value": matching})
	current, err := readElasticServiceBaselineObservation(ctx, c, target, readServers)
	if err != nil || text(current.Node, "metadata", "annotations", elasticServiceBaselineAnnotation) != matching {
		return false, errors.Join(writeErr, err, errElasticServiceContinuity)
	}
	if !slices.Equal(after.Fences, current.Fences) || !sameElasticBaselineResource(after.Storage, current.Storage) {
		return false, errElasticPlacementFence
	}
	if err := verifyElasticServiceEndpoints(current.Evacuation, current.Nodes); err != nil {
		return false, err
	}
	return true, sourceCurrent(ctx, c.run, source)
}

func readElasticServiceBaselineObservation(ctx context.Context, c client, target elasticEvacuationTarget,
	readServers func(context.Context, []object) ([]object, error)) (elasticServiceBaselineObservation, error) {
	var attempt elasticServiceBaselineObservation
	fences, err := readElasticPlacementFenceSet(ctx, c, target, false)
	if err != nil {
		return attempt, err
	}
	nodes, err := c.list(ctx, "nodes", "")
	if err != nil {
		return attempt, err
	}
	byName, err := indexed(nodes)
	if err != nil {
		return attempt, err
	}
	node := byName[target.Node]
	storage, err := c.get(ctx, "nodes.longhorn.io", "longhorn-system", target.Node, false)
	group := elasticNodeName.FindStringSubmatch(target.Node)
	if err != nil || len(group) != 3 || !elasticWorkerFenced(node, storage, target, group[2]) {
		return attempt, errElasticServiceContinuity
	}
	e := elasticEvacuation{Target: target}
	for _, request := range []struct {
		kind        string
		destination *[]object
	}{
		{"pods", &e.Storage.pods},
		{"services", &e.Services},
		{"endpointslices.discovery.k8s.io", &e.EndpointSlices},
	} {
		*request.destination, err = c.list(ctx, request.kind, "*")
		if err != nil {
			return attempt, err
		}
	}
	servers, err := readServers(ctx, nodes)
	if err != nil {
		return attempt, err
	}
	bound, err := bindElasticProviderNodes(byName, servers)
	if err != nil || !elasticProviderFenced(bound[target.Node], group[1], group[2]) {
		return attempt, errElasticServiceContinuity
	}
	return elasticServiceBaselineObservation{Node: node, Storage: storage, Fences: fences, Evacuation: e, Nodes: byName}, nil
}

func sameElasticBaselineResource(before, after object) bool {
	version := text(before, "metadata", "resourceVersion")
	return version != "" && version == text(after, "metadata", "resourceVersion") && benchmarkIdentity(before) == benchmarkIdentity(after)
}

func elasticBaselinePatchAllowed(target elasticEvacuationTarget, input []byte, program string, args []string) bool {
	expected := []string{"--context=admin@prod", "--request-timeout=20s", "patch", "node", target.Node,
		"--type=json", "--patch-file=/dev/stdin", "--field-manager=platform-longhorn-v2-migration", "--output=name"}
	var patches []object
	if program != "kubectl" || !elasticNodeName.MatchString(target.Node) || !slices.Equal(args, expected) ||
		len(input) > 131072 || json.Unmarshal(input, &patches) != nil || len(patches) != 3 {
		return false
	}
	for i, path := range []string{"/metadata/uid", "/metadata/resourceVersion", elasticServiceBaselinePath} {
		if len(patches[i]) != 3 || text(patches[i], "path") != path || text(patches[i], "value") == "" {
			return false
		}
	}
	if text(patches[0], "op") != "test" || text(patches[0], "value") != target.NodeUID ||
		text(patches[1], "op") != "test" || text(patches[2], "op") != "add" {
		return false
	}
	_, err := decodeElasticServiceBaseline(text(patches[2], "value"), target)
	return err == nil
}

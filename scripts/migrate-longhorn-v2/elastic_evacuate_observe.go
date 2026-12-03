package main

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"
)

const observeElasticEvacuationOperation = "observe-elastic-v2-evacuation"

func authorizeElasticEvacuationObservation(getenv func(string) string) (elasticEvacuationTarget, error) {
	refused := errors.New("the exact fenced elastic worker and evacuation owner must be confirmed")
	raw := getenv("LONGHORN_V2_CONFIRM")
	fields := strings.Split(raw, ":")
	if len(fields) != 8 || fields[0] != observeElasticEvacuationOperation ||
		getenv("LONGHORN_V2_OPERATION") != observeElasticEvacuationOperation ||
		getenv("LONGHORN_V2_NODE") != "" || getenv("LONGHORN_V2_DATABASE") != "" ||
		!elasticNodeName.MatchString(fields[1]) || !isolationUID.MatchString(fields[2]) ||
		!isolationUID.MatchString(fields[3]) || !providerStatsHost.MatchString("hcloud://"+fields[4]) ||
		!isolationUID.MatchString(fields[5]) || !validBenchmarkOwner(fields[6], fields[7]) {
		return elasticEvacuationTarget{}, refused
	}
	if err := authorizeWorkflow(getenv, raw); err != nil {
		return elasticEvacuationTarget{}, err
	}
	return elasticEvacuationTarget{Node: fields[1], NodeUID: fields[2], BootID: fields[3],
		ProviderID: "hcloud://" + fields[4], StorageUID: fields[5], Ownership: fields[6] + ":" + fields[7]}, nil
}

func elasticEvacuationReadCommand(ctx context.Context, input []byte, program string, args ...string) ([]byte, error) {
	if input != nil || !elasticEvacuationReadAllowed(program, args...) || !commandContextActive(ctx) {
		return nil, errors.New("elastic evacuation permits only fixed production inventory and source reads")
	}
	return inventoryExecuteCommand(ctx, program, args...)
}

func elasticEvacuationReadAllowed(program string, args ...string) bool {
	if program == "git" {
		return inventoryReadAllowed(program, args...)
	}
	if program != "kubectl" || len(args) < 5 ||
		!slices.Equal(args[:3], []string{"--context=admin@prod", "--request-timeout=20s", "get"}) {
		return false
	}
	scopes := map[string]string{
		"node": "", "nodes": "", "nodes.longhorn.io": "longhorn-system",
		"volumes.longhorn.io": "longhorn-system", "replicas.longhorn.io": "longhorn-system",
		"engines.longhorn.io": "longhorn-system", "orphans.longhorn.io": "longhorn-system",
		"enginefrontends.longhorn.io": "longhorn-system", "shards.longhorn.io": "longhorn-system",
		"shardgroups.longhorn.io": "longhorn-system", "volumeattachments.longhorn.io": "longhorn-system",
		"instancemanagers.longhorn.io": "longhorn-system", "volumeattachments.storage.k8s.io": "",
		"daemonsets": "*", "pods": "*", "services": "*", "endpointslices.discovery.k8s.io": "*",
		"validatingadmissionpolicy": "", "validatingadmissionpolicybinding": "",
	}
	scope, known := scopes[args[3]]
	if !known {
		return false
	}
	rest := args[4:]
	if rest[0] != "--output=json" && kubeName.MatchString(rest[0]) {
		rest = rest[1:]
	}
	return slices.Equal(rest, append([]string{"--output=json"}, namespaceArgs(scope)...))
}

func runElasticEvacuationObservation(ctx context.Context, target elasticEvacuationTarget, source, token string) error {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Minute)
	defer cancel()
	c := client{context: "admin@prod", run: elasticEvacuationReadCommand}
	if err := sourceCurrent(ctx, c.run, source); err != nil {
		return err
	}
	if err := observeElasticEvacuation(ctx, c, target, func(ctx context.Context, nodes []object) ([]object, error) {
		return readElasticProviderServers(ctx, nil, token, nodes)
	}); err != nil {
		return err
	}
	return sourceCurrent(ctx, c.run, source)
}

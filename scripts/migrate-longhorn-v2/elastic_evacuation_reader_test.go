package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestElasticEvacuationReaderHoldsIncompleteOrMovingInventory(t *testing.T) {
	for _, tt := range []struct {
		name        string
		missingKind string
		changeNode  bool
		changeFence bool
		changeCloud bool
		warnOnly    bool
		want        bool
	}{
		{name: "fresh complete inventory", want: true},
		{name: "missing frontend inventory", missingKind: "enginefrontends.longhorn.io"},
		{name: "missing shard inventory", missingKind: "shards.longhorn.io"},
		{name: "missing shard group inventory", missingKind: "shardgroups.longhorn.io"},
		{name: "worker changes during the read", changeNode: true},
		{name: "missing admission binding", missingKind: "validatingadmissionpolicybinding"},
		{name: "warning-only admission binding", warnOnly: true},
		{name: "admission policy changes during the read", changeFence: true},
		{name: "provider protection changes during the read", changeCloud: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e := elasticEvacuationFixture()
			kinds := map[string][]object{
				"nodes": e.Storage.nodes, "nodes.longhorn.io": e.Storage.storageNodes,
				"volumes.longhorn.io": e.Storage.volumes, "engines.longhorn.io": e.Storage.engines,
				"replicas.longhorn.io": e.Storage.replicas, "orphans.longhorn.io": e.Storage.orphans,
				"pods": e.Storage.pods, "enginefrontends.longhorn.io": e.Frontends,
				"shards.longhorn.io": e.Shards, "shardgroups.longhorn.io": e.ShardGroups,
				"volumeattachments.longhorn.io":    e.LonghornAttachments,
				"volumeattachments.storage.k8s.io": e.CSIAttachments, "daemonsets": e.DaemonSets,
				"instancemanagers.longhorn.io": e.InstanceManagers, "services": e.Services,
				"endpointslices.discovery.k8s.io": e.EndpointSlices,
			}
			for _, items := range kinds {
				for _, item := range items {
					valueObject(item, "metadata")["resourceVersion"] = "9"
				}
			}
			placement, fences := elasticPlacementFixture(t, e.Target)
			fenceReads := map[string]int{}
			if tt.warnOnly {
				valueObject(placement[0].Binding, "spec")["validationActions"] = []any{"Warn"}
			}
			c := client{context: "admin@prod", run: func(_ context.Context, _ []byte, program string, args ...string) ([]byte, error) {
				if program != "kubectl" || len(args) < 5 || args[2] != "get" {
					t.Errorf("unexpected mutation or command: %s %v", program, args)
					return nil, errors.New("fixture only reads Kubernetes")
				}
				if args[3] == tt.missingKind {
					return nil, errors.New("missing fixture inventory")
				}
				key := args[3] + "/" + args[4]
				if item := fences[key]; item != nil {
					fenceReads[key]++
					if tt.changeFence && fenceReads[key] == 2 {
						valueObject(item, "metadata")["resourceVersion"] = "10"
					}
					return json.Marshal(item)
				}
				if strings.HasPrefix(args[4], "--") {
					items, present := kinds[args[3]]
					if !present {
						return nil, errors.New("unexpected fixture inventory")
					}
					return json.Marshal(object{"items": items})
				}
				if args[3] == "node" && args[4] == e.Target.Node {
					if tt.changeNode {
						valueObject(e.Storage.nodes[0], "metadata")["resourceVersion"] = "10"
					}
					return json.Marshal(e.Storage.nodes[0])
				}
				if args[3] == "nodes.longhorn.io" && args[4] == e.Target.Node {
					for _, node := range e.Storage.storageNodes {
						if text(node, "metadata", "name") == e.Target.Node {
							return json.Marshal(node)
						}
					}
				}
				return nil, errors.New("unexpected fixture object")
			}}
			cloudReads := 0
			err := observeElasticEvacuation(t.Context(), c, e.Target, func(context.Context, []object) ([]object, error) {
				cloudReads++
				if tt.changeCloud && cloudReads > 1 {
					for _, server := range e.Servers {
						if text(server, "name") == e.Target.Node {
							valueObject(server, "protection")["delete"] = false
						}
					}
				}
				return e.Servers, nil
			})
			if (err == nil) != tt.want {
				t.Fatalf("exit success=%v, want %v (%v)", err == nil, tt.want, err)
			}
		})
	}
}

func elasticPlacementFixture(t *testing.T, target elasticEvacuationTarget) ([]elasticPlacementFence, map[string]object) {
	t.Helper()
	placement, err := elasticPlacementFences(target)
	if err != nil {
		t.Fatal(err)
	}
	fences := map[string]object{}
	for i, pair := range placement {
		for j, item := range []object{pair.Policy, pair.Binding} {
			meta := valueObject(item, "metadata")
			meta["uid"] = fmt.Sprintf("aaaaaaaa-aaaa-4aaa-8aaa-%012d", 2*i+j+1)
			meta["resourceVersion"] = "9"
			if j == 0 {
				meta["generation"] = 1
				item["status"] = object{"observedGeneration": 1, "typeChecking": object{}}
				constraints := valueObject(item, "spec", "matchConstraints")
				constraints["namespaceSelector"], constraints["objectSelector"] = object{}, object{}
			}
			fences[strings.ToLower(text(item, "kind"))+"/"+text(item, "metadata", "name")] = item
		}
	}
	return placement, fences
}

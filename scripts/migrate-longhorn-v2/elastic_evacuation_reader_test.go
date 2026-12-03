package main

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestElasticEvacuationReaderHoldsIncompleteOrMovingInventory(t *testing.T) {
	for _, tt := range []struct {
		name        string
		missingKind string
		changeNode  bool
		want        bool
	}{
		{name: "fresh complete inventory", want: true},
		{name: "missing frontend inventory", missingKind: "enginefrontends.longhorn.io"},
		{name: "missing shard inventory", missingKind: "shards.longhorn.io"},
		{name: "missing shard group inventory", missingKind: "shardgroups.longhorn.io"},
		{name: "worker changes during the read", changeNode: true},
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
			c := client{context: "admin@prod", run: func(_ context.Context, _ []byte, program string, args ...string) ([]byte, error) {
				if program != "kubectl" || len(args) < 5 || args[2] != "get" {
					t.Errorf("unexpected mutation or command: %s %v", program, args)
					return nil, errors.New("fixture only reads Kubernetes")
				}
				if args[3] == tt.missingKind {
					return nil, errors.New("missing fixture inventory")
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
			err := observeElasticEvacuation(t.Context(), c, e.Target, func(context.Context, []object) ([]object, error) {
				return e.Servers, nil
			})
			if (err == nil) != tt.want {
				t.Fatalf("exit success=%v, want %v (%v)", err == nil, tt.want, err)
			}
		})
	}
}

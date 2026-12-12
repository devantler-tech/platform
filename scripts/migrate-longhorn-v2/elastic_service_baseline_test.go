package main

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestElasticServiceBaselineWriteBindsTheFencedWorker(t *testing.T) {
	const source = "0123456789abcdef0123456789abcdef01234567"
	for _, trial := range []struct {
		name      string
		drift     bool
		lostReply bool
		wantWrite bool
	}{
		{name: "record and safe retry", wantWrite: true},
		{name: "lost reply with precise readback", lostReply: true, wantWrite: true},
		{name: "worker changed during sampling", drift: true},
	} {
		t.Run(trial.name, func(t *testing.T) {
			e := elasticEvacuationFixture()
			node := e.Storage.nodes[0]
			storage := e.Storage.storageNodes[3]
			valueObject(node, "metadata")["resourceVersion"] = "9"
			valueObject(storage, "metadata")["resourceVersion"] = "9"
			delete(valueObject(node, "metadata", "annotations"), elasticServiceBaselineAnnotation)
			_, fences := elasticPlacementFixture(t, e.Target)
			lists := map[string][]object{
				"nodes": e.Storage.nodes, "pods": e.Storage.pods, "services": e.Services,
				"endpointslices.discovery.k8s.io": e.EndpointSlices,
			}
			var writes, nodeReads int
			client := client{context: "admin@prod", run: func(_ context.Context, data []byte, program string, args ...string) ([]byte, error) {
				if program == "git" {
					return []byte(source + "\trefs/heads/main\n"), nil
				}
				if data != nil {
					if !elasticBaselinePatchAllowed(e.Target, data, program, args) {
						t.Fatal("the patch escaped the exact target and annotation boundary")
					}
					var changes []object
					if err := json.Unmarshal(data, &changes); err != nil {
						return nil, err
					}
					if text(changes[1], "value") != text(node, "metadata", "resourceVersion") {
						t.Fatal("the patch must enforce the observed Node version")
					}
					writes++
					valueObject(node, "metadata", "annotations")[elasticServiceBaselineAnnotation] = text(changes[2], "value")
					valueObject(node, "metadata")["resourceVersion"] = "10"
					if trial.lostReply {
						return nil, errors.New("lost patch response")
					}
					return []byte("node/" + e.Target.Node), nil
				}
				if program != "kubectl" || len(args) < 5 || args[2] != "get" {
					t.Fatalf("unexpected command: %s %v", program, args)
				}
				if item := fences[args[3]+"/"+args[4]]; item != nil {
					if strings.HasSuffix(args[4], "-storage") {
						t.Fatal("pre-drain capture must not require the final Longhorn placement fence")
					}
					return json.Marshal(item)
				}
				if args[3] == "nodes.longhorn.io" && args[4] == e.Target.Node {
					return json.Marshal(storage)
				}
				if items, ok := lists[args[3]]; ok && args[4] == "--output=json" {
					if args[3] == "nodes" {
						nodeReads++
						if trial.drift && nodeReads == 2 {
							valueObject(node, "metadata")["resourceVersion"] = "11"
						}
					}
					return json.Marshal(object{"items": items})
				}
				return nil, errors.New("unexpected fixture request")
			}}
			servers := func(context.Context, []object) ([]object, error) { return e.Servers, nil }
			recorded, err := recordElasticServiceBaseline(t.Context(), client, e.Target, source, servers)
			if recorded != trial.wantWrite || (err == nil) != trial.wantWrite || (writes == 1) != trial.wantWrite {
				t.Fatalf("unexpected recording result: updated=%v writes=%d error=%v", recorded, writes, err)
			}
			if trial.wantWrite {
				recorded, err = recordElasticServiceBaseline(t.Context(), client, e.Target, source, servers)
				if recorded || err != nil || writes != 1 {
					t.Fatalf("retry modified the original record: updated=%v writes=%d error=%v", recorded, writes, err)
				}
			}
		})
	}
}

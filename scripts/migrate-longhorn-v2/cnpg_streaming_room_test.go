package main

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
)

func TestStreamingRecoveryRequiresRoomForItsPods(t *testing.T) {
	const node = "prod-worker-2"
	made := 0
	pod := func(server, phase, memory, cpu string) object {
		made++
		id := fmt.Sprint("app-", made)
		return object{"metadata": object{"name": id, "namespace": "default", "uid": id, "resourceVersion": "1"}, "spec": object{"nodeName": server, "containers": []any{
			object{"name": "app", "resources": object{"requests": object{"memory": memory, "cpu": cpu}}},
		}}, "status": object{"phase": phase}}
	}
	planned := cnpgStreamingRecoveryPod(object{}, "postgres", node, nil, nil, nil)
	for _, test := range []struct {
		name  string
		pods  []object
		slots string
		want  bool
	}{
		{name: "exactly enough", pods: []object{pod(node, "Running", "896Mi", "950m")}, want: true},
		{name: "too little memory", pods: []object{pod(node, "Running", "897Mi", "100m")}},
		{name: "too little CPU", pods: []object{pod(node, "Running", "100Mi", "951m")}},
		{name: "a starting Pod counts", pods: []object{pod(node, "Pending", "897Mi", "100m")}},
		{name: "ended Pods and other servers do not count", want: true, pods: []object{
			pod(node, "Failed", "897Mi", "951m"), pod(node, "Succeeded", "897Mi", "951m"), pod("prod-worker-1", "Running", "897Mi", "951m")}},
		{name: "no Pod slot left", pods: []object{pod(node, "Running", "1Mi", "1m")}, slots: "1"},
		{name: "no Pods were read"},
		{name: "unreadable request", pods: []object{pod(node, "Running", "many", "1m")}},
	} {
		t.Run(test.name, func(t *testing.T) {
			slots := test.slots
			if slots == "" {
				slots = "110"
			}
			c := client{context: "admin@prod", run: func(_ context.Context, _ []byte, _ string, args ...string) ([]byte, error) {
				if args[3] == "pods" {
					return json.Marshal(object{"apiVersion": "v1", "kind": "List", "items": test.pods})
				}
				return json.Marshal(object{"metadata": object{"name": node, "uid": "node-uid", "resourceVersion": "9"},
					"status": object{"allocatable": object{"memory": "1Gi", "cpu": "1", "pods": slots}}})
			}}
			if err := verifyCNPGStreamingRoom(t.Context(), c, node, planned); (err == nil) != test.want {
				t.Fatalf("room check = %v, want accepted %t", err, test.want)
			}
		})
	}
}

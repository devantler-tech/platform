package main

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"
)

func TestHeldFixtureSchedulingCapacityRequiresCurrentOwnedPendingPod(t *testing.T) {
	for _, trial := range []struct {
		name        string
		message     string
		replacement bool
		scheduled   bool
		want        bool
	}{
		{name: "both eligible resources exhausted", message: "2 Insufficient cpu, 4 Insufficient memory", want: true},
		{name: "memory exhausted alongside taints", message: "3 nodes had untolerated taints, 4 Insufficient memory", want: true},
		{name: "taints alone are not capacity evidence", message: "3 nodes had untolerated taints"},
		{name: "a replacement is not owned", message: "2 Insufficient cpu", replacement: true},
		{name: "a bound pod is not pending placement", message: "2 Insufficient cpu", scheduled: true},
	} {
		t.Run(trial.name, func(t *testing.T) {
			f := newPairedReplayEvidenceFixture(t)
			binding := f.proof.Binding
			workload := pairedIdentityWorkload
			namespace := fixturePairedNamespace
			revision := pairedRestoreRevision{UID: brokerTestUID(55), Generation: 1}
			replicaName, replicaUID := workload.deployment+"-ab123", brokerTestUID(56)
			podName := replicaName + "-cd456"
			podMeta := metadata(podName, namespace, binding.Run)
			podMeta["uid"] = brokerTestUID(57)
			podMeta["labels"].(object)["app.kubernetes.io/component"] = workload.component
			podMeta["ownerReferences"] = []any{
				object{"apiVersion": "apps/v1", "kind": "ReplicaSet", "name": replicaName, "uid": replicaUID, "controller": true},
			}
			podSpec := object{}
			if trial.scheduled {
				podSpec["nodeName"] = "fixture-worker"
			}
			pod := object{
				"apiVersion": "v1", "kind": "Pod", "metadata": podMeta, "spec": podSpec,
				"status": object{"phase": "Pending", "conditions": []any{
					object{"type": "PodScheduled", "status": "False", "reason": "Unschedulable", "message": trial.message},
				}},
			}

			owner := revision.UID
			if trial.replacement {
				owner = brokerTestUID(58)
			}
			replicaMeta := metadata(replicaName, namespace, binding.Run)
			replicaMeta["uid"] = replicaUID
			replicaMeta["ownerReferences"] = []any{
				object{"apiVersion": "apps/v1", "kind": "Deployment", "name": workload.deployment, "uid": owner, "controller": true},
			}
			f.resources["replicasets.apps/"+replicaName] = object{"apiVersion": "apps/v1", "kind": "ReplicaSet", "metadata": replicaMeta}
			deploymentMeta := metadata(workload.deployment, namespace, binding.Run)
			deploymentMeta["uid"], deploymentMeta["generation"] = revision.UID, float64(revision.Generation)
			spec := object{"replicas": float64(1)}
			f.resources["deployments.apps/"+workload.deployment] = object{
				"apiVersion": "apps/v1", "kind": "Deployment", "metadata": deploymentMeta, "spec": spec,
			}

			run := f.client.command
			f.client.command = func(ctx context.Context, args []string, input []byte) ([]byte, error) {
				request := []string{"--context", "admin@prod", "--request-timeout=30s", "--namespace", namespace, "get", "pods", "-o", "json"}
				if len(input) == 0 && reflect.DeepEqual(args, request) {
					return json.Marshal(object{"items": []any{pod}})
				}
				return run(ctx, args, input)
			}
			if got := f.client.heldFixtureLacksSchedulingCapacity(binding, workload, revision, spec); got != trial.want {
				t.Fatalf("owned capacity diagnosis = %v, want %v", got, trial.want)
			}
		})
	}
}

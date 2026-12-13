package main

import (
	"testing"
	"time"
)

func TestCorootApplicationShutdownPinsTheEvictedProcess(t *testing.T) {
	requested := time.Date(2026, 12, 12, 18, 0, 0, 0, time.UTC)
	for _, trial := range []struct {
		name   string
		change func(pod, status, result object)
	}{
		{name: "clean exit"},
		{name: "different pod UID", change: func(pod, _, _ object) {
			valueObject(pod, "metadata")["uid"] = "99999999-9999-4999-8999-999999999999"
		}},
		{name: "new node", change: func(pod, _, _ object) {
			valueObject(pod, "spec")["nodeName"] = "prod-worker-2"
		}},
		{name: "foreign finalizer", change: func(pod, _, _ object) {
			valueObject(pod, "metadata")["finalizers"] = []any{"storage.platform.devantler.tech/other"}
		}},
		{name: "new container image", change: func(_, status, _ object) {
			status["imageID"] = "unverified"
		}},
		{name: "restarted container", change: func(_, status, _ object) {
			status["restartCount"] = float64(2)
		}},
		{name: "old termination", change: func(_, _, result object) {
			result["finishedAt"] = requested.Add(-time.Second).Format(time.RFC3339)
		}},
		{name: "forced termination", change: func(_, _, result object) {
			result["exitCode"], result["reason"] = float64(137), "Error"
		}},
	} {
		t.Run(trial.name, func(t *testing.T) {
			pod, member := corootApplicationShutdownFixture(requested)
			status := value(pod, "status", "containerStatuses").([]any)[0].(object)
			process, ok := corootApplicationProcess(pod, member)
			if !ok {
				t.Fatal("the running process is absent from the valid fixture")
			}
			eviction, err := corootApplicationEviction(pod, member, process)
			if err != nil || !recoveryJSONEqual(value(eviction, "deleteOptions"), object{
				"gracePeriodSeconds": int64(30), "preconditions": object{"uid": member.Pod.UID, "resourceVersion": "91"},
			}) {
				t.Fatalf("eviction must pin the resource version, UID and normal grace: %v", err)
			}
			result := object{"containerID": process.Container, "startedAt": process.StartedAt,
				"finishedAt": requested.Add(time.Second).Format(time.RFC3339), "exitCode": float64(0), "reason": "Completed"}
			valueObject(pod, "metadata")["deletionTimestamp"] = requested.Add(30 * time.Second).Format(time.RFC3339)
			status["state"] = object{"terminated": result}
			status["ready"] = false
			if trial.change != nil {
				trial.change(pod, status, result)
			}
			err = proveCorootApplicationShutdown(pod, member, process, requested, requested.Add(5*time.Second))
			if (err != nil) != (trial.change != nil) {
				t.Fatalf("unexpected clean shutdown result: %v", err)
			}
		})
	}
}

func TestCorootApplicationEvictionRejectsUnsafeObject(t *testing.T) {
	for _, field := range []string{"resourceVersion", "finalizers", "terminationGracePeriodSeconds", "container"} {
		t.Run(field, func(t *testing.T) {
			pod, member := corootApplicationShutdownFixture(time.Date(2026, 12, 12, 18, 0, 0, 0, time.UTC))
			process, ok := corootApplicationProcess(pod, member)
			if !ok {
				t.Fatal("the running process is absent from the valid fixture")
			}
			switch field {
			case "resourceVersion", "finalizers":
				delete(valueObject(pod, "metadata"), field)
			case "terminationGracePeriodSeconds":
				valueObject(pod, "spec")[field] = float64(0)
			case "container":
				value(pod, "status", "containerStatuses").([]any)[0].(object)["containerID"] =
					"containerd://0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdeb"
			}
			if _, err := corootApplicationEviction(pod, member, process); err == nil {
				t.Fatal("unsafe eviction was allowed")
			}
		})
	}
}

func corootApplicationShutdownFixture(requested time.Time) (object, corootApplicationMember) {
	member := corootApplicationMember{
		Pod: benchmarkResource{Name: "coroot-coroot-0", Namespace: corootApplicationNamespace,
			UID: "11111111-1111-4111-8111-111111111111"},
		Node: benchmarkResource{Name: "prod-worker-1", UID: "22222222-2222-4222-8222-222222222222"},
	}
	status := object{"name": "coroot", "containerID": "containerd://0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		"imageID": corootApplicationImageID, "restartCount": float64(1), "ready": true,
		"state": object{"running": object{"startedAt": requested.Add(-time.Hour).Format(time.RFC3339)}}}
	pod := object{"apiVersion": "v1", "kind": "Pod",
		"metadata": object{"name": member.Pod.Name, "namespace": member.Pod.Namespace, "uid": member.Pod.UID,
			"resourceVersion": "91", "finalizers": []any{corootApplicationShutdownFinalizer}},
		"spec":   object{"nodeName": member.Node.Name, "terminationGracePeriodSeconds": float64(30)},
		"status": object{"containerStatuses": []any{status}}}
	return pod, member
}

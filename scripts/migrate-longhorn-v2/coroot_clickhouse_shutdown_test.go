package main

import (
	"reflect"
	"testing"
	"time"
)

func TestCorootClickHouseEvictionPinsGraceAndOriginalIdentity(t *testing.T) {
	member := corootClickHouseSource{
		Pod: benchmarkResource{
			Name:      "coroot-clickhouse-shard-0-0",
			Namespace: corootClickHouseNamespace,
			UID:       "11111111-1111-4111-8111-111111111111",
		},
		Node: "prod-worker-1",
		Process: corootClickHouseProcess{
			Container: "containerd://0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
			StartedAt: "2026-12-02T18:00:00Z",
			Restarts:  2,
		},
	}
	for _, trial := range []struct {
		name        string
		change      func(pod, status object)
		wantBlocked bool
	}{
		{name: "owned current process"},
		{name: "no owned shutdown retention", wantBlocked: true, change: func(pod, _ object) {
			delete(valueObject(pod, "metadata"), "finalizers")
		}},
		{name: "pod already terminating", wantBlocked: true, change: func(pod, _ object) {
			valueObject(pod, "metadata")["deletionTimestamp"] = "2026-12-02T21:48:00Z"
		}},
		{name: "process became unready", wantBlocked: true, change: func(_, status object) {
			status["ready"] = false
		}},
		{name: "no version precondition", wantBlocked: true, change: func(pod, _ object) {
			delete(valueObject(pod, "metadata"), "resourceVersion")
		}},
	} {
		t.Run(trial.name, func(t *testing.T) {
			status := object{
				"name": corootClickHouseContainer, "containerID": member.Process.Container, "imageID": corootClickHouseImage,
				"restartCount": float64(member.Process.Restarts), "ready": true,
				"state": object{"running": object{"startedAt": member.Process.StartedAt}},
			}
			pod := object{
				"apiVersion": "v1", "kind": "Pod",
				"metadata": object{
					"name": member.Pod.Name, "namespace": member.Pod.Namespace, "uid": member.Pod.UID,
					"resourceVersion": "901", "finalizers": []any{"storage.platform.devantler.tech/clickhouse-copy"},
				},
				"spec":   object{"nodeName": member.Node},
				"status": object{"containerStatuses": []any{status}},
			}
			if trial.change != nil {
				trial.change(pod, status)
			}
			eviction, err := corootClickHouseEviction(pod, member)
			if (err != nil) != trial.wantBlocked {
				t.Fatalf("unexpected eviction preparation result %v", err)
			}
			if !trial.wantBlocked {
				want := object{
					"apiVersion": "policy/v1", "kind": "Eviction",
					"metadata": object{"name": member.Pod.Name, "namespace": member.Pod.Namespace},
					"deleteOptions": object{
						"gracePeriodSeconds": int64(155),
						"preconditions":      object{"uid": member.Pod.UID, "resourceVersion": "901"},
					},
				}
				if !reflect.DeepEqual(eviction, want) {
					t.Fatal("eviction must retain the disruption budget, grace and both identity preconditions")
				}
			}
		})
	}
}

func TestCorootClickHouseRequiresTheSelectedProcessToStopCleanly(t *testing.T) {
	requested := time.Date(2026, 12, 2, 20, 0, 0, 0, time.UTC)
	checked := requested.Add(2 * time.Minute)
	member := corootClickHouseSource{
		Pod: benchmarkResource{
			Name:      "coroot-clickhouse-shard-0-0",
			Namespace: corootClickHouseNamespace,
			UID:       "11111111-1111-4111-8111-111111111111",
		},
		Node: "prod-worker-1",
		Process: corootClickHouseProcess{
			Container: "containerd://0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
			StartedAt: requested.Add(-time.Hour).Format(time.RFC3339),
			Restarts:  2,
		},
	}
	for _, trial := range []struct {
		name   string
		change func(pod, status, termination object)
	}{
		{name: "clean exit"},
		{name: "different pod identity", change: func(pod, _, _ object) {
			valueObject(pod, "metadata")["uid"] = "99999999-9999-4999-8999-999999999999"
		}},
		{name: "different container identity", change: func(_, _, termination object) {
			termination["containerID"] = "containerd://different"
		}},
		{name: "restart after planning", change: func(_, status, _ object) {
			status["restartCount"] = float64(3)
		}},
		{name: "killed at timeout", change: func(_, _, termination object) {
			termination["exitCode"] = float64(137)
			termination["reason"] = "Error"
		}},
		{name: "reported signal despite zero exit code", change: func(_, _, termination object) {
			termination["signal"] = float64(9)
		}},
		{name: "old termination result", change: func(_, _, termination object) {
			termination["finishedAt"] = requested.Add(-time.Second).Format(time.RFC3339)
		}},
		{name: "termination after the observation", change: func(_, _, termination object) {
			termination["finishedAt"] = checked.Add(time.Second).Format(time.RFC3339)
		}},
		{name: "no acknowledged delete", change: func(pod, _, _ object) {
			delete(valueObject(pod, "metadata"), "deletionTimestamp")
		}},
	} {
		t.Run(trial.name, func(t *testing.T) {
			termination := object{
				"containerID": member.Process.Container,
				"startedAt":   member.Process.StartedAt,
				"finishedAt":  requested.Add(80 * time.Second).Format(time.RFC3339),
				"exitCode":    float64(0),
				"reason":      "Completed",
			}
			status := object{
				"name": corootClickHouseContainer, "containerID": member.Process.Container,
				"imageID": corootClickHouseImage, "restartCount": float64(member.Process.Restarts),
				"state": object{"terminated": termination},
			}
			pod := object{
				"apiVersion": "v1", "kind": "Pod",
				"metadata": object{
					"name": member.Pod.Name, "namespace": member.Pod.Namespace, "uid": member.Pod.UID,
					"deletionTimestamp": requested.Add(155 * time.Second).Format(time.RFC3339),
				},
				"spec":   object{"nodeName": member.Node},
				"status": object{"containerStatuses": []any{status}},
			}
			if trial.change != nil {
				trial.change(pod, status, termination)
			}
			if err := proveCorootClickHouseCleanShutdown(pod, member, requested, checked); (err != nil) != (trial.change != nil) {
				t.Fatalf("unexpected shutdown result %v", err)
			}
		})
	}
}

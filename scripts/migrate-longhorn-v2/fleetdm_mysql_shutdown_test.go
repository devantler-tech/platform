package main

import (
	"testing"
	"time"
)

func TestFleetDMMySQLShutdownBindsTheOriginalProcess(t *testing.T) {
	requested := time.Date(2026, 12, 3, 21, 28, 0, 0, time.UTC)
	const log = "2026-12-03T21:28:01.100000000Z 2026-12-03T21:28:01.000000Z 0 [System] [MY-010910] [Server] /usr/sbin/mysqld: Shutdown complete (mysqld 8.4.10) MySQL Community Server - GPL."
	for _, trial := range []struct {
		name      string
		container func(object)
		log       string
	}{
		{name: "clean original", log: log},
		{name: "missing application shutdown", log: ""},
		{name: "stale log", log: "2026-12-03T21:27:59.100000000Z 2026-12-03T21:27:59.000000Z 0 [System] [MY-010910] [Server] /usr/sbin/mysqld: Shutdown complete (mysqld 8.4.10) MySQL Community Server - GPL."},
		{name: "wrong server version", log: "2026-12-03T21:28:01.100000000Z 2026-12-03T21:28:01.000000Z 0 [System] [MY-010910] [Server] /usr/sbin/mysqld: Shutdown complete (mysqld 8.4.9) MySQL Community Server - GPL."},
		{name: "termination by signal", log: log, container: func(status object) {
			valueObject(status, "state", "terminated")["signal"] = float64(9)
		}},
		{name: "different container epoch", log: log, container: func(status object) {
			status["restartCount"] = float64(2)
		}},
		{name: "wrong pod identity", log: log},
	} {
		t.Run(trial.name, func(t *testing.T) {
			pod, binding, status := fleetDMMySQLShutdownFixture(requested)
			if trial.name == "wrong pod identity" {
				valueObject(pod, "metadata")["uid"] = "ee247580-c199-4d86-b134-b0623f1c854b"
			}
			if trial.container != nil {
				trial.container(status)
			}
			err := proveFleetDMMySQLShutdown(pod, binding, requested, requested.Add(3*time.Second), []byte(trial.log))
			if (err == nil) != (trial.name == "clean original") {
				t.Fatalf("unexpected shutdown verdict: %v", err)
			}
		})
	}
}

func fleetDMMySQLShutdownFixture(requested time.Time) (object, fleetDMMySQLSource, object) {
	binding := fleetDMMySQLSource{
		Controller: benchmarkResource{Name: fleetDMMySQLController, Namespace: fleetDMNamespace, UID: "a7fd216b-6ccc-4488-b91c-e60137616da4"},
		Pod:        benchmarkResource{Name: fleetDMMySQLPod, Namespace: fleetDMNamespace, UID: "2714dfd9-08fe-4aca-b927-44a5a6c554ab"},
		Container:  "containerd://29b14ab0e9236605dbe872bc0ba7d03ebdf65944f80106c94aeef352219b2991",
		StartedAt:  requested.Add(-time.Hour).Format(time.RFC3339Nano),
		Restarts:   1,
		Node:       "mysql-worker",
		Revision:   "fleetdm-mysql-reviewed",
	}
	status := object{
		"name": "mysql", "imageID": fleetDMMySQLImage, "containerID": binding.Container, "restartCount": float64(binding.Restarts),
		"state": object{"terminated": object{
			"containerID": binding.Container, "reason": "Completed", "exitCode": float64(0),
			"startedAt": binding.StartedAt, "finishedAt": requested.Add(2 * time.Second).Format(time.RFC3339Nano),
		}},
	}
	pod := object{
		"apiVersion": "v1", "kind": "Pod",
		"metadata": object{
			"name": fleetDMMySQLPod, "namespace": fleetDMNamespace, "uid": binding.Pod.UID,
			"deletionTimestamp": requested.Add(30 * time.Second).Format(time.RFC3339Nano),
			"labels":            object{"controller-revision-hash": binding.Revision},
			"ownerReferences": []any{object{
				"apiVersion": "apps/v1", "kind": "StatefulSet", "name": binding.Controller.Name,
				"uid": binding.Controller.UID, "controller": true,
			}},
		},
		"spec":   object{"nodeName": binding.Node},
		"status": object{"containerStatuses": []any{status}},
	}
	return pod, binding, status
}

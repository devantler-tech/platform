package main

import (
	"strings"
	"testing"
	"time"
)

func TestFleetDMShutdownFinalizerBindsTheExactMySQLProcess(t *testing.T) {
	run, source := "7100001", strings.Repeat("a", 40)
	requested := time.Date(2026, 12, 3, 21, 28, 0, 0, time.UTC)
	proof := &fleetDMShutdownReadback{requested: requested, observed: requested.Add(3 * time.Second),
		log: []byte("2026-12-03T21:28:01.100000000Z 2026-12-03T21:28:01.000000Z 0 [System] [MY-010910] [Server] /usr/sbin/mysqld: Shutdown complete (mysqld 8.4.10) MySQL Community Server - GPL.")}
	for _, drift := range []string{"", "changed pod", "restarted container", "other workflow", "origin already terminating"} {
		t.Run(drift, func(t *testing.T) {
			pod, binding, container := fleetDMMySQLShutdownFixture(requested)
			metadata, status := valueObject(pod, "metadata"), valueObject(pod, "status")
			deletion := metadata["deletionTimestamp"]
			stopped := container["state"]
			delete(metadata, "deletionTimestamp")
			metadata["resourceVersion"] = "27"
			metadata["finalizers"] = []any{"external.test/protection"}
			metadata["annotations"] = object{"example.test/app": "keep"}
			status["phase"], status["conditions"] = "Running", readyConditions()
			container["ready"], container["state"] = true, object{"running": object{"startedAt": binding.StartedAt}}
			switch drift {
			case "changed pod":
				metadata["uid"] = "10000000-0000-0000-0000-000000000001"
			case "restarted container":
				container["restartCount"] = float64(binding.Restarts + 1)
			case "other workflow":
				valueObject(pod, "metadata", "annotations")[fleetDMPauseOwner] = "foreign"
			case "origin already terminating":
				metadata["deletionTimestamp"] = deletion
			}
			hold, err := fleetDMShutdownFinalizerChanges(pod, binding, run, source, nil)
			if (err == nil) != (drift == "") {
				t.Fatalf("unexpected shutdown hold: %v", err)
			}
			if drift != "" {
				return
			}
			finalizers := value(hold[0], "value").([]any)
			if len(finalizers) != 2 || finalizers[0] != "external.test/protection" || finalizers[1] != fleetDMShutdownFinalizer ||
				text(hold[1], "value", "example.test/app") != "keep" {
				t.Fatal("the shutdown hold changed metadata from a different owner")
			}
			metadata["finalizers"], metadata["annotations"] = finalizers, value(hold[1], "value")
			if _, err := fleetDMShutdownFinalizerChanges(pod, binding, run, source, proof); err == nil {
				t.Fatal("the deletion hold was released before the original Pod was marked for deletion")
			}
			metadata["deletionTimestamp"] = deletion
			if _, err := fleetDMShutdownFinalizerChanges(pod, binding, run, source, proof); err == nil {
				t.Fatal("the deletion mark was mistaken for a clean MySQL shutdown")
			}
			container["state"] = stopped
			drop, err := fleetDMShutdownFinalizerChanges(pod, binding, run, source, proof)
			if err != nil || len(drop) != 4 {
				t.Fatalf("the owned deletion hold could not be released: %v", err)
			}
			left := value(drop[2], "value").([]any)
			if len(left) != 1 || left[0] != "external.test/protection" {
				t.Fatal("a foreign finalizer was released")
			}
		})
	}
}

func TestFleetDMEarlyRecoveryReleasesOnlyTheExitedOriginalPod(t *testing.T) {
	run, source := "7100001", strings.Repeat("a", 40)
	requested := time.Date(2026, 12, 3, 21, 28, 0, 0, time.UTC)
	observed := requested.Add(3 * time.Second)
	for _, drift := range []string{"", "changed pod", "other workflow", "still running", "failed exit", "exit before request"} {
		t.Run(drift, func(t *testing.T) {
			pod, binding, container := fleetDMMySQLShutdownFixture(requested)
			metadata := valueObject(pod, "metadata")
			metadata["resourceVersion"] = "27"
			metadata["finalizers"] = []any{"external.test/protection", fleetDMShutdownFinalizer}
			metadata["annotations"] = object{fleetDMPauseOwner: run + ":" + source}
			switch drift {
			case "changed pod":
				metadata["uid"] = "10000000-0000-0000-0000-000000000001"
			case "other workflow":
				valueObject(pod, "metadata", "annotations")[fleetDMPauseOwner] = "foreign"
			case "still running":
				container["state"] = object{"running": object{"startedAt": binding.StartedAt}}
			case "failed exit":
				valueObject(container, "state", "terminated")["exitCode"] = float64(1)
			case "exit before request":
				valueObject(container, "state", "terminated")["finishedAt"] = requested.Add(-time.Second).Format(time.RFC3339)
			}
			drop, err := fleetDMExitedOriginalHoldChanges(pod, binding, run, source, requested, observed)
			if (err == nil) != (drift == "") {
				t.Fatalf("unexpected recovery result: %v", err)
			}
			if drift != "" {
				return
			}
			if len(drop) != 4 || len(value(drop[2], "value").([]any)) != 1 || value(drop[2], "value").([]any)[0] != "external.test/protection" {
				t.Fatal("the recovery changed a foreign finalizer")
			}
			if err := proveFleetDMMySQLShutdown(pod, binding, requested, observed, nil); err == nil {
				t.Fatal("a stopped process was accepted as proof for a copy")
			}
		})
	}
}

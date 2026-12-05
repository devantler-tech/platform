package main

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"
)

func TestRecoveryRuntimeWaitsForACompleteStableStorageSnapshot(t *testing.T) {
	poll := readinessPoll
	readinessPoll = time.Millisecond
	t.Cleanup(func() { readinessPoll = poll })

	// A volume can already report attached while the engine and replicas from
	// the same multi-resource read still reflect the preceding attach.
	settled := evacuatedFixture()
	transition := evacuatedFixture()
	valueObject(transition.engines[0], "status")["currentState"] = "starting"
	calls := 0
	got, err := waitForRecoveryRuntime(t.Context(), func(context.Context) (inventory, error) {
		calls++
		current := transition
		if calls == 2 {
			current = settled
		}
		return current, verifyRedundancy(current)
	})
	if err != nil || calls != 2 || !reflect.DeepEqual(got, settled) {
		t.Fatalf("the strict runtime proof did not wait for a fresh stable read: calls=%d err=%v", calls, err)
	}
}

func TestRecoveryRuntimeRejectsIncompleteEvidence(t *testing.T) {
	poll := readinessPoll
	readinessPoll = time.Millisecond
	t.Cleanup(func() { readinessPoll = poll })

	t.Run("persistent insufficient copies", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Millisecond)
		defer cancel()
		unhealthy := evacuatedFixture()
		unhealthy.replicas = unhealthy.replicas[1:]
		got, err := waitForRecoveryRuntime(ctx, func(context.Context) (inventory, error) {
			return unhealthy, verifyRedundancy(unhealthy)
		})
		if !errors.Is(err, context.DeadlineExceeded) || !reflect.DeepEqual(got, inventory{}) {
			t.Fatalf("incomplete copies leaked a usable runtime snapshot: err=%v", err)
		}
	})

	for _, tt := range []struct {
		name   string
		change func(inventory)
	}{
		{name: "engine identity mismatch", change: func(s inventory) { valueObject(s.engines[0], "spec")["dataEngine"] = "v2" }},
		{name: "faulted volume", change: func(s inventory) { valueObject(s.volumes[0], "status")["robustness"] = "faulted" }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			wrong := evacuatedFixture()
			tt.change(wrong)
			calls := 0
			got, err := waitForRecoveryRuntime(t.Context(), func(context.Context) (inventory, error) {
				calls++
				return wrong, verifyRedundancy(wrong)
			})
			if err == nil || calls != 1 || !reflect.DeepEqual(got, inventory{}) {
				t.Fatalf("unsafe state was retryable or returned evidence: calls=%d err=%v", calls, err)
			}
		})
	}
}

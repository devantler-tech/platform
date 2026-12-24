package main

import "testing"

func TestRecoverySlotAllowsIdenticalRetryAndRefusesOverwrite(t *testing.T) {
	for _, trial := range []struct {
		name    string
		actual  string
		receipt []byte
		reject  bool
	}{
		{name: "empty slot"},
		{name: "matching archive missing receipt", actual: "next"},
		{name: "complete retry after lost acknowledgment", actual: "next", receipt: []byte("next\n")},
		{name: "different archive", actual: "previous", reject: true},
		{name: "different completion receipt", actual: "next", receipt: []byte("previous\n"), reject: true},
		{name: "receipt without its archive", receipt: []byte("next\n"), reject: true},
		{name: "receipt exists but corrupt", actual: "next", receipt: []byte{}, reject: true},
	} {
		t.Run(trial.name, func(t *testing.T) {
			if err := checkRecoverySlot("next", trial.actual, trial.receipt); (err != nil) != trial.reject {
				t.Fatalf("got %v, want refusal %t", err, trial.reject)
			}
		})
	}
}

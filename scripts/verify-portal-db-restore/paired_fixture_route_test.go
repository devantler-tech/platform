package main

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestPairedFixtureReservesOnlyTheHeldService(t *testing.T) {
	for _, fault := range []string{"", "identity already running", "different created service", "changed namespace"} {
		t.Run(fault, func(t *testing.T) {
			f := newPairedReplayEvidenceFixture(t)
			expected := f.proof.Binding
			authority := pairedRestoreAuthority{NamespaceUID: expected.NamespaceUID, Policy: expected.Policy, Portal: expected.Portal, Identity: expected.Identity}
			if fault == "changed namespace" {
				authority.NamespaceUID = "12345678-1000-4000-8000-000000000000"
			}
			observe := f.client.command
			creates := 0
			f.client.command = func(ctx context.Context, args []string, payload []byte) ([]byte, error) {
				switch strings.Join(args[3:], " ") {
				case "--namespace " + fixturePairedNamespace + " get pods -o json":
					labels := object{"cnpg.io/cluster": "identity-restore"}
					if fault == "identity already running" {
						labels = pairedIdentitySelector(fixturePairedRun)
					}
					return json.Marshal(object{"items": []object{{"metadata": object{"labels": labels}}}})
				case "create -f - -o json":
					creates++
					var actual object
					if err := json.Unmarshal(payload, &actual); err != nil {
						return nil, err
					}
					if str(actual, "kind") != "Service" || str(actual, "metadata", "name") != "accounts-restore" ||
						str(actual, "metadata", "labels", ownerKey) != fixturePairedRun ||
						str(actual, "metadata", "namespace") != fixturePairedNamespace ||
						!reflect.DeepEqual(value(actual, "spec", "selector"), pairedIdentitySelector(fixturePairedRun)) {
						t.Fatal("only the exact private service may be created")
					}
					created := f.resources["services/accounts-restore"]
					if fault == "different created service" {
						created = object{"metadata": object{"uid": "12345678-2000-4000-8000-000000000000"}}
					}
					return json.Marshal(created)
				default:
					return observe(ctx, args, payload)
				}
			}
			binding, err := f.client.reservePairedFixtureIdentityRoute(fixturePairedRun, authority)
			allowed := fault == ""
			if (err == nil) != allowed || allowed && binding != expected {
				t.Fatalf("unexpected held service binding: %+v, %v", binding, err)
			}
			if (allowed || fault == "different created service") && creates != 1 ||
				(fault == "identity already running" || fault == "changed namespace") && creates != 0 {
				t.Fatalf("unexpected service creation count %d", creates)
			}
		})
	}
}

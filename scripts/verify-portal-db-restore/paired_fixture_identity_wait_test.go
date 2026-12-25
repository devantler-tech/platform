package main

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"
)

const identityProviderKey = "deployments.apps/accounts-restore"

// The rehearsals of 24 and 25 December 2026 both stopped at the guard. In the
// second one the accepted provider had just dropped out of service on a busy
// server. Later steps wait for that, and for nothing else.
func TestLaterStepsWaitOnlyForAnUnavailableProvider(t *testing.T) {
	outage := func(provider object) {
		provider["status"].(object)["readyReplicas"] = 0
		provider["status"].(object)["conditions"].([]any)[0].(object)["status"] = "False"
	}
	recovery := func(provider object) {
		provider["status"].(object)["readyReplicas"] = 1
		provider["status"].(object)["conditions"].([]any)[0].(object)["status"] = "True"
	}
	for name, trial := range map[string]struct {
		third func(identity map[string]object, pod object)
		want  error
	}{
		"back in service": {third: func(identity map[string]object, _ object) {
			recovery(identity[identityProviderKey])
		}},
		"edited during the outage": {want: refusal{"identity-deployment"}, third: func(identity map[string]object, _ object) {
			identity[identityProviderKey]["metadata"].(object)["generation"] = 2
		}},
		"policy edited during the outage": {want: refusal{"identity-policy"}, third: func(identity map[string]object, _ object) {
			recovery(identity[identityProviderKey])
			identity["ciliumnetworkpolicies.cilium.io/fixture-identity-egress"]["metadata"].(object)["generation"] = 2
		}},
		"pod replaced during the outage": {want: refusal{"identity-pod-changed"}, third: func(identity map[string]object, pod object) {
			recovery(identity[identityProviderKey])
			pod["metadata"].(object)["uid"] = brokerTestUID(9)
		}},
		"time runs out during a check": {want: refusal{"identity-not-available"}},
	} {
		t.Run(name, func(t *testing.T) {
			f, _, _ := fixtureIdentityStartTest(t, "")
			identity, resources, pod := readyFixtureTestIdentity(t, f)
			outage(resources[identityProviderKey])
			ctx, stop := context.WithCancel(f.client.ctx)
			defer stop()
			f.client.ctx = ctx
			if trial.third == nil {
				trial.third = func(map[string]object, object) { stop() }
			}
			f.client.interval = time.Millisecond
			reads, observe := 0, f.client.command
			f.client.command = func(ctx context.Context, args []string, payload []byte) ([]byte, error) {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				at := slices.Index(args, "get")
				if at < 0 || len(args) <= at+1 {
					return observe(ctx, args, payload)
				}
				if args[at+1] == "pods" {
					return json.Marshal(object{"items": []object{pod}})
				}
				key := args[at+1] + "/" + args[at+2]
				// The third pass starts by reading the guard's Service.
				if key == "services/"+pairedFixtureGuardService {
					if reads++; reads == 3 {
						trial.third(resources, pod)
					}
				}
				if resources[key] != nil {
					return json.Marshal(resources[key])
				}
				return observe(ctx, args, payload)
			}
			if err := f.client.checkFixtureIdentity(identity); err != trial.want {
				t.Fatalf("got %v, want %v", err, trial.want)
			}
			if reads < 3 {
				t.Fatalf("the provider was checked %d times, want at least 3", reads)
			}
		})
	}
}

func TestProviderProbeAllowsForABusyServer(t *testing.T) {
	deployment := pairedFixtureIdentityDeployment(fixturePairedRun, fixturePairedNamespace, "accounts.example.test", "identity-restore-server", "", object{})
	container := value(deployment, "spec", "template", "spec", "containers").([]any)[0].(object)
	timeout, _ := value(container, "readinessProbe", "timeoutSeconds").(int)
	period, _ := value(container, "readinessProbe", "periodSeconds").(int)
	if timeout < 10 || period <= timeout {
		t.Fatalf("the probe gives the provider %d s every %d s, want at least 10 s and no overlap", timeout, period)
	}
}

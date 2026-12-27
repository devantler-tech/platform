package main

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strconv"
	"testing"
	"time"
)

func TestHeldEntryProbeOnlyPermitsEgressToTheRestoredEntryListeners(t *testing.T) {
	run := fixturePairedRun
	resources := pairedFixtureEntryProbePlan(run)
	probe, policy := resources[0], resources[1]
	pod, _ := probe["spec"].(object)
	egress, _ := value(policy, "spec", "egress").([]any)
	labels := value(policy, "spec", "endpointSelector", "matchLabels").(object)
	if len(egress) != 3 || value(policy, "spec", "ingress") != nil || len(labels) != 2 || labels[ownerKey] != run ||
		pod["automountServiceAccountToken"] != false || pod["volumes"] != nil {
		t.Fatal("the fixture probe gained unrelated access or credentials")
	}
	for i, entry := range egress {
		rule := entry.(object)
		targets := rule["toEndpoints"].([]any)
		selector := targets[0].(object)["matchLabels"].(object)
		if len(rule) != 2 || len(targets) != 1 || selector[ownerKey] != run ||
			len(selector) != 2 || selector["app.kubernetes.io/component"] != pairedEntryListeners[i].workload.component ||
			!reflect.DeepEqual(rule["toPorts"], []any{object{"ports": []any{
				object{"port": strconv.Itoa(int(pairedEntryListeners[i].port)), "protocol": "TCP"},
			}}}) {
			t.Fatal("the held probe reaches something other than the exact fixture listener")
		}
	}
}

func TestHeldEntryProbeBindsTheAdmittedPortlessPod(t *testing.T) {
	run := fixturePairedRun
	uid := brokerTestUID(92)
	for _, trial := range []struct {
		name         string
		withListener bool
	}{
		{name: pairedEntryProbeName},
		{name: pairedEntryProbeName, withListener: true},
		{name: "fixture-post-replay-entry-probe"},
	} {
		plan := pairedFixtureEntryProbePlan(run)[0]
		plan["metadata"].(object)["name"] = trial.name
		live := normalizePairedFixture(t, plan)
		live["metadata"].(object)["uid"] = uid
		spec := live["spec"].(object)
		spec["nodeName"] = "fixture-test-node"
		if trial.withListener {
			spec["containers"].([]any)[0].(object)["ports"] = []any{object{"containerPort": 8443}}
		}
		live["status"] = object{
			"phase": "Running", "podIP": "10.1.1.10",
			"conditions":        []any{object{"type": "Ready", "status": "True"}},
			"containerStatuses": []any{object{"name": "probe", "ready": true, "imageID": pairedEntryProbeImage}},
		}
		response, err := json.Marshal(live)
		if err != nil {
			t.Fatal(err)
		}
		k := client{ctx: t.Context(), command: func(_ context.Context, args []string, input []byte) ([]byte, error) {
			if len(input) != 0 || !slices.Contains(args, "get") || !slices.Contains(args, trial.name) {
				t.Fatal("expected a read of the held entry probe")
			}
			return response, nil
		}}
		got, err := k.boundFixtureEntryProbe(run, uid, plan)
		if trial.withListener {
			if err == nil {
				t.Fatal("accepted a probe with an unplanned listener")
			}
		} else if err != nil || got.uid != uid || got.node != "fixture-test-node" {
			t.Fatalf("rejected the admitted credential-free probe: %v", err)
		}
	}
}

func TestRetireHeldEntryProbeChecksUIDAndAbsenceBeforeReusingTheName(t *testing.T) {
	tests := []struct {
		name        string
		podName     string
		replacement bool
		deleteRace  bool
		wantCalls   int
	}{
		{name: "both fresh observations", podName: "fixture-post-replay-entry-probe", wantCalls: 6},
		{name: "foreign probe name", podName: "foreign-pod"},
		{name: "replacement before delete", podName: "fixture-post-replay-entry-probe", deleteRace: true, wantCalls: 1},
		{name: "replacement after delete", podName: "fixture-post-replay-entry-probe", replacement: true, wantCalls: 3},
	}
	for _, trial := range tests {
		t.Run(trial.name, func(t *testing.T) {
			binding := pairedRestoreBinding{Run: fixturePairedRun, NamespaceUID: brokerTestUID(1)}
			probe := pairedEntryProbePod{name: trial.podName, uid: brokerTestUID(92)}
			calls := 0
			k := client{ctx: t.Context(), command: func(_ context.Context, args []string, input []byte) ([]byte, error) {
				calls++
				switch (calls - 1) % 3 {
				case 0:
					if !slices.Equal(args[3:], []string{"delete", "--raw=/api/v1/namespaces/" + fixturePairedNamespace + "/pods/" + probe.name, "-f", "-"}) {
						t.Fatalf("unexpected probe deletion resource: %q", args[3:])
					}
					var options object
					if err := json.Unmarshal(input, &options); err != nil || str(options, "kind") != "DeleteOptions" ||
						str(options, "preconditions", "uid") != probe.uid || str(options, "propagationPolicy") != "Foreground" {
						t.Fatal("probe deletion was missing its exact UID precondition")
					}
					if trial.deleteRace {
						return nil, errRefused
					}
				case 1:
					if !slices.Equal(args[3:], []string{"--namespace", fixturePairedNamespace, "wait", "--for=delete", "pod/" + probe.name, "--timeout=45s"}) {
						t.Fatalf("unexpected probe wait: %q", args[3:])
					}
				case 2:
					if !slices.Equal(args[3:], []string{"--namespace", fixturePairedNamespace, "get", "pods", probe.name, "--ignore-not-found=true", "-o", "json"}) {
						t.Fatalf("unexpected probe absence check: %q", args[3:])
					}
					if trial.replacement {
						return json.Marshal(object{"metadata": object{"uid": brokerTestUID(93), "name": probe.name}})
					}
				}
				return nil, nil
			}}
			err := k.retireHeldFixtureEntryProbe(binding, probe)
			if trial.name == "both fresh observations" && err == nil {
				probe.uid = brokerTestUID(93)
				err = k.retireHeldFixtureEntryProbe(binding, probe)
			}
			if (err == nil) != (trial.name == "both fresh observations") || calls != trial.wantCalls {
				t.Fatalf("unexpected probe cleanup outcome: %v, %d calls", err, calls)
			}
		})
	}
}

func TestFixtureEntryAfterCleanup(t *testing.T) {
	binding := newPairedReplayEvidenceFixture(t).proof.Binding
	input := pairedFixtureHeldEntryInput{Import: pairedFixtureImportReceipt{Binding: binding}}
	targets := [3]pairedEntryProbePod{{name: "one"}, {name: "two"}, {name: "three"}}
	policy := pairedFixtureEntryProbePlan(binding.Run)[1]
	uid := brokerTestUID(92)
	for _, tc := range []struct {
		fault string
		want  string
	}{
		{"target read", "fixture-entry-target-services-read"},
		{"target check", "fixture-entry-target-services"},
		{"target changed", "targets-changed"},
		{"policy read", "probe-policy-read"},
		{"policy changed", "probe-policy-changed"},
		{"unchanged", ""},
	} {
		t.Run(tc.fault, func(t *testing.T) {
			reads := 0
			k := client{ctx: t.Context(), command: func(_ context.Context, args []string, _ []byte) ([]byte, error) {
				reads++
				if reads != 1 || !slices.Contains(args, "get") {
					t.Fatal("unexpected second read or non-read operation")
				}
				if tc.fault == "target read" || tc.fault == "policy read" {
					return []byte("fictional response"), errors.New("fictional read error")
				}
				return json.Marshal(object{"metadata": object{"name": "replacement"}})
			}}
			current := targets
			var err error
			switch tc.fault {
			case "target read", "target check":
				current, err = k.fixtureEntryTargets(input)
			case "target changed":
				current[2].node = "different"
			}
			checked := false
			err = fixtureEntryAfterCleanup(targets, current, err, func() error {
				checked = true
				if tc.fault == "unchanged" {
					return nil
				}
				return k.checkHeldFixturePolicy(binding, policy, uid)
			})
			if checked != (tc.fault == "unchanged" || tc.fault == "policy read" || tc.fault == "policy changed") {
				t.Fatal("policy check was skipped or ran after a target failure")
			}
			if tc.want == "" {
				if err != nil {
					t.Fatal("unchanged entry was rejected")
				}
			} else if err == nil || err.Error() != "refused in phase fixture-entry-hold-after-cleanup/"+tc.want {
				t.Fatal("expected only the cleanup phase and the sanitized failure category")
			}
		})
	}
}

// Reuse the running fictional broker so each failure goes through the real
// target checks after a successful gateway Service read.
func assertFixtureEntryReads(t *testing.T, k client, input pairedFixtureHeldEntryInput) {
	t.Helper()
	service := pairedFixtureGatewayService(fixturePairedRun, fixturePairedNamespace)
	service["metadata"].(object)["uid"] = brokerTestUID(81)
	service["metadata"].(object)["resourceVersion"] = "51"
	service["spec"].(object)["clusterIP"] = "192.0.2.81"
	input.Gateway.Service = pairedServiceRef(service)
	input.Gateway.Deployment = pairedRestoreRevision{UID: brokerTestUID(82), Generation: 1}
	deployment := pairedFixtureGatewayDeployment(fixturePairedRun, fixturePairedNamespace)
	deployment["metadata"].(object)["uid"] = input.Gateway.Deployment.UID
	deployment["metadata"].(object)["generation"] = 1
	_, gatewayPod := fixtureTestAvailable(deployment, brokerTestUID(83), brokerTestUID(84))
	read := k.command
	for _, tc := range []struct {
		resource, name, want string
	}{
		{"deployments.apps", pairedFixtureDexServiceName, "fixture-broker-deployment"},
		{"services", pairedFixtureDexServiceName, "fixture-broker-service"},
		{"replicasets.apps", pairedFixtureDexServiceName + "-fixture", "fixture-broker-replicaset"},
		{"secrets", pairedFixturePortalOIDCSecret, "fixture-broker-portal-secret"},
		{"deployments.apps", pairedIdentityWorkload.deployment, "identity-deployment"},
		{"pods", "-o", "fixture-gateway-pod"},
		{"replicasets.apps", pairedFixturePortalAppName + "-fixture", "fixture-gateway-replicaset"},
	} {
		for _, failed := range []bool{true, false} {
			want := tc.want
			if failed {
				want += "-read"
			}
			t.Run(want, func(t *testing.T) {
				gateway, injected := false, false
				k.command = func(ctx context.Context, args []string, payload []byte) ([]byte, error) {
					if injected || !slices.Contains(args, "get") {
						t.Fatal("unexpected operation after failure or non-read operation")
					}
					if len(args) <= 7 || args[5] != "get" {
						return read(ctx, args, payload)
					}
					resource, name := args[6], args[7]
					switch {
					case resource == "services" && name == pairedFixturePortalAppName:
						return json.Marshal(service)
					case resource == "deployments.apps" && name == pairedFixturePortalAppName:
						gateway = true
						return json.Marshal(deployment)
					case resource == "pods" && !gateway:
						return read(ctx, args, payload)
					case resource == tc.resource && name == tc.name:
						injected = true
						if failed {
							return []byte("fictional response"), errors.New("fictional read error")
						}
						return json.Marshal(object{"items": []object{}})
					case resource == "pods":
						return json.Marshal(object{"items": []object{gatewayPod}})
					}
					return read(ctx, args, payload)
				}
				targets, err := k.fixtureEntryTargets(input)
				err = fixtureEntryAfterCleanup([3]pairedEntryProbePod{}, targets, err, func() error {
					t.Fatal("policy check after target failure")
					return nil
				})
				if !injected || err != (refusal{"fixture-entry-hold-after-cleanup/" + want}) {
					t.Fatal("wrong or unsanitized nested target failure")
				}
			})
		}
	}
}

func TestHeldEntryDenialRequiresTheExactDestinationEvent(t *testing.T) {
	started := time.Date(2026, 12, 2, 20, 1, 0, 0, time.UTC)
	from := pairedEntryProbePod{name: "fixture-held-entry-probe", address: "10.1.1.10", node: "source-node"}
	target := pairedEntryProbePod{name: "portal-restore-fixture", address: "10.1.1.20", node: "destination-node"}
	for _, test := range []struct {
		name   string
		offset time.Duration
		pass   bool
	}{
		{name: "in window", offset: time.Second, pass: true},
		{name: "receiving clock behind", offset: -time.Second, pass: true},
		{name: "receiving clock ahead", offset: 3 * time.Second, pass: true},
		{name: "flow too early", offset: -3 * time.Second},
		{name: "flow too late", offset: 5 * time.Second},
		{name: "successful connection"}, {name: "no flow"}, {name: "source egress", offset: time.Second},
		{name: "wrong destination", offset: time.Second}, {name: "missing events", offset: time.Second},
	} {
		fault := test.name
		t.Run(fault, func(t *testing.T) {
			k := client{ctx: t.Context(), command: func(_ context.Context, args []string, input []byte) ([]byte, error) {
				if len(input) != 0 || !slices.Contains(args, "exec") {
					t.Fatal("observer attempted an unrelated action")
				}
				if slices.Contains(args, "curl") || slices.Contains(args, from.name) {
					if !slices.Contains(args, "https://10.1.1.20:8443/healthz") {
						t.Fatal("probe did not use the fixed private endpoint")
					}
					if fault == "successful connection" {
						return []byte("FIXTURE_ENTRY_CURL=0\n"), nil
					}
					return []byte("FIXTURE_ENTRY_CURL=28\n"), nil
				}
				if !slices.Contains(args, "hubble") || !slices.Contains(args, "cilium-receiving") {
					t.Fatal("observer did not read the receiving agent")
				}
				if !slices.Contains(args, started.Add(-2*time.Second).Format(time.RFC3339Nano)) ||
					!slices.Contains(args, started.Add(4*time.Second).Format(time.RFC3339Nano)) {
					t.Error("observer did not apply the same bounded clock tolerance to the Hubble query")
				}
				if fault == "no flow" {
					return nil, nil
				}
				direction, address := "INGRESS", target.address
				if fault == "source egress" {
					direction = "EGRESS"
				}
				if fault == "wrong destination" {
					address = "10.1.1.70"
				}
				result, err := json.Marshal(object{"flow": object{
					"verdict": "DROPPED", "drop_reason_desc": "POLICY_DENIED", "traffic_direction": direction,
					"time": started.Add(test.offset).Format(time.RFC3339Nano), "node_name": target.node,
					"source":      object{"namespace": fixturePairedNamespace, "pod_name": from.name},
					"destination": object{"namespace": fixturePairedNamespace, "pod_name": target.name},
					"IP":          object{"source": from.address, "destination": address},
					"l4":          object{"TCP": object{"destination_port": 8443, "flags": object{"SYN": true}}},
				}})
				if fault == "missing events" {
					result = append(result, []byte(`{"lost_events":{}}`)...)
				}
				return result, err
			}}
			count := 0
			now := func() time.Time {
				count++
				return started.Add(time.Duration(count-1) * 2 * time.Second)
			}
			err := k.observePairedFixtureEntryDenial(fixturePairedNamespace, from, target, pairedFixtureGatewayPort,
				"cilium-receiving", target.node, now)
			if (err == nil) != test.pass {
				t.Fatalf("unexpected denied connection result for %q: %v", fault, err)
			}
		})
	}
}

func TestEntryHoldRefusesARouteFromAnotherRestoreBeforeAnyCommand(t *testing.T) {
	binding := newPairedReplayEvidenceFixture(t).proof.Binding
	foreign := binding
	foreign.IdentityService.UID = brokerTestUID(92)
	input := pairedFixtureHeldEntryInput{
		Import:   pairedFixtureImportReceipt{Imported: true, Binding: binding, Source: pairedFixtureSourceReceipt{Run: binding.Run}},
		Identity: pairedFixtureIdentityStart{Binding: binding}, Broker: pairedFixtureBrokerStart{Binding: foreign},
		Gateway: pairedFixtureGatewayStart{pairedFixturePortalStart: pairedFixturePortalStart{Binding: binding}},
	}
	k := client{ctx: t.Context(), command: func(_ context.Context, _ []string, _ []byte) ([]byte, error) {
		t.Fatal("foreign fixture entered the cluster command path")
		return nil, nil
	}}
	if _, err := k.verifyPairedFixtureEntryHold(binding.Run, input); err == nil {
		t.Fatal("unexpected proof for an unbound broker")
	}
}

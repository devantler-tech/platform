package main

import (
	"context"
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"
)

func TestRestoredFixtureIdentityStartsOnlyUnderTheExactBoundHold(t *testing.T) {
	readyRefusals := map[string]string{
		"changed hold after Ready":        "fixture-identity-ready-binding",
		"changed guard route after Ready": "fixture-identity-ready-guard-route",
		"changed guard trust after start": "fixture-identity-ready-guard-transport",
	}
	for _, fault := range []string{
		"", "changed material", "wrong namespace", "changed guard service", "changed Secret", "changed Secret on readback",
		"extra sidecar", "extra host port", "changed hold before Ready", "changed policy on readback",
		"changed hold after Ready", "changed guard route after Ready", "changed guard trust after start", "foreign ReplicaSet", "pod injection",
	} {
		t.Run(fault, func(t *testing.T) {
			f, _, material := fixtureIdentityStartTest(t, "")
			guard := addFixtureGuardTestService(f)
			imported := pairedFixtureImportReceipt{
				Imported: true, Binding: f.proof.Binding,
				Source: pairedFixtureSourceReceipt{Run: fixturePairedRun}, IdentityMaterialSHA256: material.digest(),
				Guard: guard,
			}
			if fault == "changed material" {
				imported.IdentityMaterialSHA256 = strings.Repeat("c", 64)
			}
			if fault == "wrong namespace" {
				imported.Binding.NamespaceUID = "12345678-1000-4000-8000-000000000000"
			}
			if fault == "changed guard service" {
				f.resources["services/guard-restore"]["metadata"].(object)["resourceVersion"] = "801"
			}
			observe := f.client.command
			created := map[string]object{}
			var readyPod object
			var sequence []string
			f.client.command = func(ctx context.Context, args []string, payload []byte) ([]byte, error) {
				if strings.Join(args[3:], " ") == "create -f - -o json" {
					uid := "20000000-0000-4000-8000-00000000000" + string(rune('1'+len(sequence)))
					item, err := fixtureTestCreateObject(payload, uid)
					if err != nil {
						return nil, err
					}
					name := str(item, "metadata", "name")
					sequence = append(sequence, name)
					if str(item, "kind") == "Secret" {
						if item["immutable"] != true {
							t.Fatal("provider credentials were writable")
						}
						if name == "paired-fixture-identity-tls" && len(item["data"].(object)) != 2 {
							t.Fatal("the provider TLS projection included unexpected trust material")
						}
						if name == "paired-fixture-guard-trust" && (len(item["data"].(object)) != 1 || decodedFixtureSecret(item, "ca.crt") == "") {
							t.Fatal("provider trust carried more than the callback's public authority")
						}
						if fault == "changed Secret" {
							item["data"] = object{"masterkey": "not-the-source-key"}
						}
					}
					if str(item, "kind") == "Deployment" {
						pod := value(item, "spec", "template", "spec").(object)
						if fault == "extra sidecar" {
							pod["containers"] = append(pod["containers"].([]any), object{"name": "unexpected"})
						}
						if fault == "extra host port" {
							app := pod["containers"].([]any)[0].(object)
							app["ports"].([]any)[0].(object)["hostPort"] = 8443
						}
						replicaUID := "20000000-0000-4000-8000-000000000097"
						podUID := "20000000-0000-4000-8000-000000000098"
						replica, podResult := fixtureTestAvailable(item, replicaUID, podUID)
						if fault == "foreign ReplicaSet" {
							owner := replica["metadata"].(object)["ownerReferences"].([]any)[0].(object)
							owner["uid"] = "20000000-0000-4000-8000-000000000099"
						}
						created["replicasets.apps/accounts-restore-fixture"] = replica
						if fault == "pod injection" {
							podResult["spec"] = object{}
						}
						readyPod = podResult
						if fault == "changed hold before Ready" {
							f.resources[policyKey]["metadata"].(object)["generation"] = float64(2)
						}
					}
					resource := map[string]string{"Secret": "secrets", "CiliumNetworkPolicy": "ciliumnetworkpolicies.cilium.io", "Deployment": "deployments.apps"}
					created[resource[str(item, "kind")]+"/"+name] = item
					return json.Marshal(item)
				}
				if len(args) > 7 && args[3] == "--namespace" && args[4] == fixturePairedNamespace && args[5] == "get" {
					if args[6] == "pods" {
						pods := []object{}
						if readyPod != nil {
							pods = append(pods, readyPod)
						}
						return json.Marshal(object{"items": pods})
					}
					if item := created[args[6]+"/"+args[7]]; item != nil {
						if fault == "changed Secret on readback" && args[6] == "secrets" {
							item["data"] = object{"masterkey": "not-the-source-key"}
						}
						if fault == "changed guard trust after start" && args[7] == "paired-fixture-guard-trust" && readyPod != nil {
							item["data"] = object{"ca.crt": "replaced-root"}
						}
						if fault == "changed policy on readback" && args[6] == "ciliumnetworkpolicies.cilium.io" {
							item["spec"] = object{"endpointSelector": object{}}
						}
						if fault == "changed hold after Ready" && args[6] == "replicasets.apps" {
							f.resources[policyKey]["metadata"].(object)["generation"] = float64(2)
						}
						return json.Marshal(item)
					}
					if fault == "changed guard route after Ready" && args[6] == "services" &&
						args[7] == pairedFixtureGuardService && readyPod != nil {
						f.resources["services/"+pairedFixtureGuardService]["metadata"].(object)["resourceVersion"] = "801"
					}
				}
				return observe(ctx, args, payload)
			}
			started, err := f.client.startPairedFixtureIdentity(fixturePairedRun, imported, material)
			if (err == nil) != (fault == "") || fault == "" &&
				(started.Deployment.UID == "" || started.PodUID != "20000000-0000-4000-8000-000000000098" ||
					started.Guard != guard || started.Transport.TrustUID == "" || started.Transport.Digest == "") {
				t.Fatalf("unexpected held provider result: %+v, %v", started, err)
			}
			if phase, check := readyRefusals[fault]; check && err != (refusal{phase}) {
				t.Fatalf("held provider returned %v, want refusal in phase %s", err, phase)
			}
			want := []string{"paired-fixture-identity-tls", "paired-fixture-identity-master", "paired-fixture-guard-serving",
				"paired-fixture-guard-trust", "fixture-identity-egress", "fixture-identity-database-ingress", "accounts-restore"}
			switch fault {
			case "changed material", "wrong namespace", "changed guard service":
				want = nil
			case "changed Secret", "changed Secret on readback":
				want = want[:1]
			}
			if !reflect.DeepEqual(sequence, want) {
				t.Fatalf("unexpected provider writes: %v", sequence)
			}
		})
	}
}

func addFixtureGuardTestService(f *pairedReplayEvidenceFixture) pairedFixtureGuardRoute {
	const serviceUID = "50000000-0000-4000-8000-000000000001"
	guard := pairedFixtureGuardServicePlan(fixturePairedRun, fixturePairedNamespace)
	meta := guard["metadata"].(object)
	meta["uid"], meta["resourceVersion"] = serviceUID, "800"
	spec := guard["spec"].(object)
	spec["clusterIP"], spec["clusterIPs"] = fixtureGuardTestIP, []any{fixtureGuardTestIP}
	// Match the JSON number types returned by the API in the tests.
	f.resources["services/guard-restore"] = guard
	return pairedFixtureGuardRoute{Service: pairedRestoreService{UID: serviceUID, ResourceVersion: "800"}, Address: fixtureGuardTestIP}
}

func readyFixtureTestIdentity(t *testing.T, f *pairedReplayEvidenceFixture) (pairedFixtureIdentityStart, map[string]object, object) {
	t.Helper()
	binding := f.proof.Binding
	guard := addFixtureGuardTestService(f)
	authority := pairedRestoreAuthority{
		NamespaceUID: binding.NamespaceUID, Policy: binding.Policy, Portal: binding.Portal, Identity: binding.Identity,
	}
	plan, err := f.client.planPairedFixtureIdentity(binding.Run, authority, guard.Address)
	if err != nil {
		t.Fatal(err)
	}
	items := plan["items"].([]object)
	deployment := items[3]
	deployment["metadata"].(object)["uid"], deployment["metadata"].(object)["generation"] = brokerTestUID(1), 1
	replica, pod := fixtureTestAvailable(deployment, brokerTestUID(2), brokerTestUID(3))
	resources := map[string]object{
		"deployments.apps/accounts-restore":         deployment,
		"replicasets.apps/accounts-restore-fixture": replica,
	}
	policies := [2]string{brokerTestUID(6), brokerTestUID(7)}
	for index, policy := range items[:2] {
		meta := policy["metadata"].(object)
		meta["uid"], meta["generation"] = policies[index], 1
		resources["ciliumnetworkpolicies.cilium.io/"+str(meta, "name")] = policy
	}
	secrets, err := pairedFixtureGuardTransportSecrets(binding)
	if err != nil {
		t.Fatal(err)
	}
	transport := pairedFixtureGuardTransport{
		ServingUID: brokerTestUID(4), TrustUID: brokerTestUID(5), Digest: fixtureGuardTransportDigest(secrets[0], secrets[1]),
	}
	for index, uid := range []string{transport.ServingUID, transport.TrustUID} {
		secret := secrets[index]
		secret["metadata"].(object)["uid"] = uid
		resources["secrets/"+str(secret, "metadata", "name")] = secret
	}
	return pairedFixtureIdentityStart{
		Binding: binding, Deployment: pairedRestoreRevision{UID: brokerTestUID(1), Generation: 1}, PodUID: brokerTestUID(3),
		Guard: guard, Transport: transport, Policies: policies,
	}, resources, pod
}

func fixtureIdentityStartTest(t *testing.T, dir string) (*pairedReplayEvidenceFixture, *os.Root, pairedFixtureIdentityMaterial) {
	t.Helper()
	f := newPairedReplayEvidenceFixture(t)
	f.resources[identityKey]["status"].(object)["certificates"] = object{
		"serverCASecret": "identity-restore-server", "serverAltDNSNames": []any{"identity-restore-rw"},
	}
	if dir == "" {
		dir = t.TempDir()
	}
	writeFixtureNativeIdentityMaterial(t, dir, fixturePairedRun, "")
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	material, err := readPairedFixtureIdentityMaterial(root, fixturePairedRun)
	if err != nil {
		t.Fatal(err)
	}
	return f, root, material
}

func fixtureTestCreateObject(payload []byte, uid string) (object, error) {
	var item object
	if err := json.Unmarshal(payload, &item); err != nil {
		return nil, err
	}
	if str(item, "metadata", "namespace") != fixturePairedNamespace || str(item, "metadata", "labels", ownerKey) != fixturePairedRun {
		return nil, errRefused
	}
	meta := item["metadata"].(object)
	meta["uid"], meta["generation"] = uid, 1
	return item, nil
}

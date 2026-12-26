package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestRestoredFixtureBrokerStartsOnlyBehindTheHeldIdentity(t *testing.T) {
	for _, fault := range []string{
		"", "foreign provider", "changed archive", "existing broker", "widened egress",
		"changed service", "changed pod", "replaced egress before start",
		"replaced portal secret before start", "replaced portal secret at readiness",
	} {
		t.Run(fault, func(t *testing.T) {
			dir := t.TempDir()
			f, root, material := fixtureIdentityStartTest(t, dir)
			binding := f.proof.Binding
			identity, resources, identityPod := readyFixtureTestIdentity(t, f)
			pods := []object{identityPod}
			storePairedFixtureJSON(t, filepath.Join(dir, "dex-client.json"), pairedFixtureDexCredentials{
				ClientID: "archived-fixture", ClientSecret: "fictional-credential-for-held-broker",
				Redirect: "https://dex-restore." + fixturePairedNamespace + ".svc.cluster.local/callback",
			})
			raw, err := root.ReadFile("dex-client.json")
			if err != nil {
				t.Fatal(err)
			}
			input := pairedFixtureIdentityInput{
				Import: pairedFixtureImportReceipt{
					Imported: true, Binding: binding, IdentityMaterialSHA256: material.digest(), Guard: identity.Guard,
					Source: pairedFixtureSourceReceipt{Run: fixturePairedRun, DexClientSHA256: pairedPolicyDigest(raw)},
				},
				Identity: identity,
			}
			switch fault {
			case "foreign provider":
				input.Identity.PodUID = brokerTestUID(99)
			case "changed archive":
				input.Import.Source.DexClientSHA256 = strings.Repeat("a", 64)
			case "existing broker":
				pods = append(pods, object{"metadata": object{"labels": pairedFixtureBrokerSelector(fixturePairedRun)}})
			}
			var writes []string
			read := f.client.command
			f.client.command = func(ctx context.Context, args []string, payload []byte) ([]byte, error) {
				if strings.Join(args[3:], " ") == "create -f - -o json" {
					item, err := fixtureTestCreateObject(payload, brokerTestUID(11+len(writes)))
					if err != nil {
						return nil, err
					}
					name := str(item, "metadata", "name")
					writes = append(writes, name)
					kind := str(item, "kind")
					resource := map[string]string{
						"Secret": "secrets", "Service": "services", "Deployment": "deployments.apps",
						"CiliumNetworkPolicy": "ciliumnetworkpolicies.cilium.io",
					}
					switch kind {
					case "Service":
						item["metadata"].(object)["resourceVersion"] = "51"
						item["spec"].(object)["clusterIP"] = "192.0.2.51"
					case "Deployment":
						replica, pod := fixtureTestAvailable(item, brokerTestUID(30), brokerTestUID(31))
						resources["replicasets.apps/dex-restore-fixture"] = replica
						if fault == "changed pod" {
							pod["spec"] = object{}
						}
						pods = append(pods, pod)
					}
					resources[resource[kind]+"/"+name] = item
					return json.Marshal(item)
				}
				if len(args) > 7 && args[3] == "--namespace" && args[4] == fixturePairedNamespace && args[5] == "get" {
					if args[6] == "pods" && args[7] == "-o" {
						return json.Marshal(object{"items": pods})
					}
					if item := resources[args[6]+"/"+args[7]]; item != nil {
						switch {
						case fault == "changed service" && args[6] == "services":
							item["spec"].(object)["externalIPs"] = []any{"192.0.2.52"}
						case fault == "widened egress" && args[7] == pairedFixtureBrokerEgress:
							item["spec"].(object)["egress"] = []any{object{}}
						case fault == "replaced egress before start" && args[7] == pairedFixtureBrokerEgress && len(writes) >= 5:
							item["metadata"].(object)["uid"] = brokerTestUID(91)
						case args[7] == pairedFixturePortalOIDCSecret &&
							(fault == "replaced portal secret before start" && len(writes) == 5 ||
								fault == "replaced portal secret at readiness" && len(writes) == 6):
							item["metadata"].(object)["uid"] = brokerTestUID(90)
						}
						return json.Marshal(item)
					}
				}
				return read(ctx, args, payload)
			}
			result, err := f.client.startPairedFixtureBroker(fixturePairedRun, input, root)
			if (err == nil) != (fault == "") {
				t.Fatalf("unexpected broker result: %+v, %v", result, err)
			}
			expected := []string{
				pairedFixtureBrokerSecret, pairedFixturePortalOIDCSecret, pairedFixtureDexServiceName,
				pairedFixtureBrokerEgress, pairedFixtureBrokerProviderIngress, pairedFixtureDexServiceName,
			}
			switch fault {
			case "foreign provider", "changed archive", "existing broker":
				expected = nil
			case "changed service":
				expected = expected[:3]
			case "widened egress":
				expected = expected[:4]
			case "replaced egress before start", "replaced portal secret before start":
				expected = expected[:5]
			}
			if !reflect.DeepEqual(writes, expected) {
				t.Fatalf("unexpected broker writes: %v", writes)
			}
			if fault == "" {
				if result.Binding != binding || result.PodUID != brokerTestUID(31) || result.Service.UID != brokerTestUID(13) ||
					result.PortalSecretUID != brokerTestUID(12) {
					t.Fatalf("result does not bind the exact broker and portal credential: %+v", result)
				}
				assertFixtureBrokerSecrets(t, resources, material.ca)
				assertFixtureEntryReads(t, f.client, pairedFixtureHeldEntryInput{
					Import: input.Import, Identity: identity, Broker: result,
				})
			}
		})
	}
}

func brokerTestUID(index int) string {
	return fmt.Sprintf("30000000-0000-4000-8000-%012d", index)
}

func fixtureTestAvailable(deployment object, replicaUID, podUID string) (object, object) {
	name := str(deployment, "metadata", "name")
	labels := value(deployment, "spec", "template", "metadata", "labels")
	podSpec := value(deployment, "spec", "template", "spec").(object)
	statuses := []any{}
	for _, entry := range podSpec["containers"].([]any) {
		statuses = append(statuses, object{"name": str(entry.(object), "name"), "ready": true, "imageID": "fixture-pinned-image"})
	}
	deployment["status"] = object{"readyReplicas": 1, "observedGeneration": 1,
		"conditions": []any{object{"type": "Available", "status": "True"}}}
	metadata := func(name, uid, kind, owner, ownerUID string) object {
		return object{"name": name, "namespace": fixturePairedNamespace, "uid": uid, "labels": labels,
			"ownerReferences": []any{object{"apiVersion": "apps/v1", "kind": kind, "name": owner, "uid": ownerUID, "controller": true}}}
	}
	replicaName := name + "-fixture"
	replica := object{"apiVersion": "apps/v1", "kind": "ReplicaSet",
		"metadata": metadata(replicaName, replicaUID, "Deployment", name, str(deployment, "metadata", "uid"))}
	pod := object{"apiVersion": "v1", "kind": "Pod", "spec": podSpec,
		"metadata": metadata(replicaName+"-pod", podUID, "ReplicaSet", replicaName, replicaUID),
		"status": object{"phase": "Running", "conditions": []any{object{"type": "Ready", "status": "True"}},
			"containerStatuses": statuses}}
	return replica, pod
}

func assertFixtureBrokerSecrets(t *testing.T, resources map[string]object, providerCA string) {
	t.Helper()
	decode := func(data object, key string) string {
		raw, err := base64.StdEncoding.DecodeString(str(data, key))
		if err != nil || len(raw) == 0 {
			t.Fatalf("invalid projection for %s", key)
		}
		return string(raw)
	}
	broker := resources["secrets/"+pairedFixtureBrokerSecret]["data"].(object)
	portal := resources["secrets/"+pairedFixturePortalOIDCSecret]["data"].(object)
	if len(broker) != 4 || len(portal) != 2 || decode(broker, "provider-ca.crt") != providerCA {
		t.Fatal("broker and portal received overlapping or unrelated authority")
	}
	host := "dex-restore." + fixturePairedNamespace + ".svc.cluster.local"
	if !validPairedFixtureIdentityTLS(decode(portal, "ca.crt"), decode(broker, "tls.crt"), decode(broker, "tls.key"), host) {
		t.Fatal("broker TLS does not match the portal trust root and exact hostname")
	}
	var config object
	if err := json.Unmarshal([]byte(decode(broker, "dex.json")), &config); err != nil {
		t.Fatal(err)
	}
	connectors, _ := config["connectors"].([]any)
	clients, _ := config["staticClients"].([]any)
	if len(connectors) != 1 || len(clients) != 1 || str(config, "issuer") != "https://"+host ||
		str(config, "storage", "type") != "memory" || str(config, "web", "https") != "0.0.0.0:5556" ||
		value(config, "oauth2", "pkce", "enforce") != true || config["enablePasswordDB"] != false {
		t.Fatal("broker did not use the bounded authorization-code profile")
	}
	connector := connectors[0].(object)
	client := clients[0].(object)
	if str(connector, "id") != "customer-zitadel" ||
		str(connector, "config", "clientID") != "archived-fixture" || str(connector, "config", "pkceChallenge") != "S256" ||
		str(client, "id") != "business-portal" || str(client, "secret") != decode(portal, "client-secret") ||
		str(client, "secret") == str(connector, "config", "clientSecret") {
		t.Fatal("the bound customer connector and portal client authority differ")
	}
}

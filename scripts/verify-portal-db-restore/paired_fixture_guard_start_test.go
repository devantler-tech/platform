package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestRestoredGuardOnlyStartsWithItsAuthenticatedReaderAndHeldProvider(t *testing.T) {
	for _, fault := range []string{"", "changed source", "changed provider policy", "reader changed", "edge not ready"} {
		t.Run(fault, func(t *testing.T) {
			dir := t.TempDir()
			f, root, material := fixtureIdentityStartTest(t, dir)
			identity, resources, identityPod := readyFixtureTestIdentity(t, f)
			binding := identity.Binding
			input := pairedFixtureIdentityInput{
				Identity: identity,
				Import:   guardFixtureImportReceipt(t, dir, root, identity, material),
			}
			switch fault {
			case "changed source":
				input.Import.Source.GuardSHA256 = strings.Repeat("b", 64)
			case "changed provider policy":
				resources["ciliumnetworkpolicies.cilium.io/fixture-identity-egress"]["metadata"].(object)["generation"] = 2
			}
			pods := []object{identityPod}
			var writes []string
			observe := f.client.command
			f.client.command = func(ctx context.Context, args []string, payload []byte) ([]byte, error) {
				if strings.Join(args[3:], " ") == "create -f - -o json" {
					item, err := fixtureTestCreateObject(payload, brokerTestUID(41+len(writes)))
					if err != nil {
						return nil, err
					}
					name := str(item, "metadata", "name")
					writes = append(writes, name)
					switch str(item, "kind") {
					case "Secret":
						reader := decodedFixtureSecret(item, "reader.json")
						if len(item["data"].(object)) != 2 || !strings.Contains(reader, "fictional-reader-token") ||
							strings.Contains(reader, "fictional-writer-token") || decodedFixtureSecret(item, "provider-ca.crt") != material.ca {
							t.Fatal("the guard did not receive only its reader and the provider's CA")
						}
						resources["secrets/"+name] = item
						if fault == "reader changed" {
							response, marshalErr := json.Marshal(item)
							item["data"] = object{}
							return response, marshalErr
						}
					case "CiliumNetworkPolicy":
						resources["ciliumnetworkpolicies.cilium.io/"+name] = item
					case "Deployment":
						replica, pod := fixtureTestAvailable(item, brokerTestUID(48), brokerTestUID(49))
						resources["replicasets.apps/"+str(replica, "metadata", "name")] = replica
						resources["deployments.apps/"+name] = item
						if fault == "edge not ready" {
							value(pod, "status", "containerStatuses").([]any)[0].(object)["ready"] = false
						}
						pods = append(pods, pod)
					default:
						t.Errorf("unexpected guard write %s", name)
					}
					return json.Marshal(item)
				}
				if len(args) > 7 && args[3] == "--namespace" && args[4] == fixturePairedNamespace && args[5] == "get" {
					if args[6] == "pods" {
						return json.Marshal(object{"items": pods})
					}
					if item := resources[args[6]+"/"+args[7]]; item != nil {
						return json.Marshal(item)
					}
				}
				return observe(ctx, args, payload)
			}
			started, err := f.client.startPairedFixtureGuard(binding.Run, input, root)
			if (err == nil) != (fault == "") || fault == "" &&
				(started.Deployment.UID == "" || started.PodUID != brokerTestUID(49) || started.Route != identity.Guard) {
				t.Fatalf("unexpected guard readiness: %+v, %v", started, err)
			}
			expected := []string{"paired-fixture-guard-reader", "fixture-guard-egress",
				"fixture-guard-provider-ingress", "fixture-provider-guard-ingress", "guard-restore"}
			switch fault {
			case "changed source", "changed provider policy":
				expected = nil
			case "reader changed":
				expected = expected[:1]
			}
			if !slices.Equal(writes, expected) {
				t.Fatalf("attempted unexpected guard writes: %v", writes)
			}
		})
	}
}

func guardFixtureImportReceipt(t *testing.T, dir string, root *os.Root, identity pairedFixtureIdentityStart, material pairedFixtureIdentityMaterial) pairedFixtureImportReceipt {
	t.Helper()
	usersDigest := writeGuardFixtureArchives(t, dir)
	raw, err := root.ReadFile("guard-authorities.json")
	if err != nil {
		t.Fatal(err)
	}
	return pairedFixtureImportReceipt{
		Imported: true, Binding: identity.Binding, Guard: identity.Guard, IdentityMaterialSHA256: material.digest(),
		Source: pairedFixtureSourceReceipt{
			Run: identity.Binding.Run, GuardSHA256: pairedPolicyDigest(raw), UsersSHA256: usersDigest,
			Image: "ghcr.io/devantler-tech/business-site@sha256:" + strings.Repeat("a", 64),
		},
	}
}

func writeGuardFixtureArchives(t *testing.T, dir string) string {
	t.Helper()
	roster := strings.ReplaceAll(pairedPortalFixtureUsers, "5678", fixturePairedRun)
	if err := os.WriteFile(filepath.Join(dir, "users.json"), []byte(roster), 0o600); err != nil {
		t.Fatal(err)
	}
	users, err := readPairedFixtureUsers(fixturePairedRun, strings.NewReader(roster))
	if err != nil {
		t.Fatal(err)
	}
	storePairedFixtureJSON(t, filepath.Join(dir, "guard-authorities.json"), pairedFixtureGuardAuthorities{
		Reader: pairedFixtureGuardReader{
			Issuer: users.Issuer, Organization: users.Organization, Instance: "129301", SigningKey: "fictional-signing-key",
			ReaderToken: "fictional-reader-token", Registration: pairedFixtureGuardRegistration{
				TargetID: "765432", Endpoint: "https://guard-restore." + fixturePairedNamespace + ".svc.cluster.local/check",
			},
		},
		Writer: pairedFixtureGuardWriter{ControlID: users.Users[1].ID, Token: "fictional-writer-token"},
	})
	return pairedPolicyDigest([]byte(roster))
}

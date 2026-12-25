package main

import (
	"context"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPreparePairedFixtureReplayBindsTheJournalAndReadyGuard(t *testing.T) {
	for _, fault := range []string{"", "wrong journal scope", "wrong namespace", "changed pod", "replaced reader", "changed database trust"} {
		t.Run(fault, func(t *testing.T) {
			dir := t.TempDir()
			f, root, material := fixtureIdentityStartTest(t, dir)
			input, identityPod, guardPod := installedFixtureReplayGuard(t, f, root, dir, material)
			users, err := readPairedFixtureArchiveUsers(root, input.Import.Source)
			if err != nil {
				t.Fatal(err)
			}
			addFixtureReplayDatabaseTestInputs(t, f)
			journal := fixtureReplayJournal{
				Account: strings.Repeat("a", 32), Bucket: "fictional-journal", Namespace: fixturePairedNamespace,
				pairedFixtureJournalCredential: pairedFixtureJournalCredential{Access: "fictional-storage-access", Secret: "fictional-storage-secret"},
				IndexKey:                       strings.Repeat("b", 64), EnvelopeKey: strings.Repeat("c", 64),
			}
			input.JournalScope = pairedPolicyDigest([]byte(journal.Account + "/" + journal.Bucket + "/" + journal.Namespace))
			switch fault {
			case "wrong journal scope":
				input.JournalScope = strings.Repeat("d", 64)
			case "wrong namespace":
				journal.Namespace += "-other"
				input.JournalScope = pairedPolicyDigest([]byte(journal.Account + "/" + journal.Bucket + "/" + journal.Namespace))
			case "changed pod":
				input.Guard.PodUID = brokerTestUID(70)
			case "replaced reader":
				f.resources["secrets/"+pairedFixtureGuardReaderSecret]["metadata"].(object)["uid"] = brokerTestUID(70)
			}
			writeRoot := t.TempDir()
			storePairedFixtureJSON(t, filepath.Join(writeRoot, fixtureReplayJournalFile), journal)
			runner, err := os.OpenRoot(writeRoot)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = runner.Close() })
			writes := 0
			reads := 0
			observe := f.client.command
			f.client.command = func(ctx context.Context, args []string, payload []byte) ([]byte, error) {
				if strings.Join(args[3:], " ") == "create -f - -o json" {
					writes++
					item, err := fixtureTestCreateObject(payload, brokerTestUID(60))
					if err != nil {
						return nil, err
					}
					f.resources["secrets/"+pairedReplaySecret] = item
					return json.Marshal(item)
				}
				if len(args) > 7 && args[3] == "--namespace" && args[4] == fixturePairedNamespace && args[5] == "get" {
					switch args[6] {
					case "pods":
						return json.Marshal(object{"items": []object{identityPod, guardPod}})
					case "secrets":
						if fault == "changed database trust" && args[7] == "portal-restore-ca" {
							reads++
							if reads > 1 {
								f.resources["secrets/portal-restore-ca"]["metadata"].(object)["resourceVersion"] = "999"
							}
						}
					}
					if item := f.resources[args[6]+"/"+args[7]]; item != nil {
						return json.Marshal(item)
					}
				}
				return observe(ctx, args, payload)
			}
			prepared, err := f.client.preparePairedFixtureReplay(fixturePairedRun, input, root, runner)
			if fault != "" {
				if err == nil || writes != 0 {
					t.Fatal("an unbound replay attempt created a credential projection")
				}
				return
			}
			projection := f.resources["secrets/"+pairedReplaySecret]
			var settings pairedFixtureReplayProjection
			if err != nil || writes != 1 || prepared.Inputs.UID != brokerTestUID(60) || prepared.JournalAccount != journal.Account ||
				prepared.JournalScope != input.JournalScope || prepared.Image != input.Import.Source.Image ||
				!f.client.matchesPairedReplayInputs(prepared.Binding, prepared.Inputs) ||
				!readPairedRestoreInput(strings.NewReader(decodedFixtureSecret(projection, pairedReplayInput)), &settings) ||
				settings.Hold != input.Import.Binding || settings.Organization != users.Organization ||
				settings.Issuer != "https://dex-restore."+fixturePairedNamespace+".svc.cluster.local" ||
				!strings.Contains(decodedFixtureSecret(projection, "provider-guard.json"), "fictional-reader-token") ||
				!strings.Contains(decodedFixtureSecret(projection, "provider-writer.json"), "fictional-writer-token") ||
				decodedFixtureSecret(projection, "provider-ca.crt") != material.ca {
				t.Fatalf("the held replay projection was not bound to the fixture: %v", err)
			}
		})
	}
}

func installedFixtureReplayGuard(t *testing.T, f *pairedReplayEvidenceFixture, root *os.Root, dir string, material pairedFixtureIdentityMaterial) (pairedFixtureReplayPrepareInput, object, object) {
	t.Helper()
	identity, resources, identityPod := readyFixtureTestIdentity(t, f)
	binding := identity.Binding
	imported := guardFixtureImportReceipt(t, dir, root, identity, material)
	secret, err := readFixtureGuardReaderSecret(root, imported)
	if err != nil {
		t.Fatal(err)
	}
	guard := pairedFixtureGuardStart{
		Binding: binding, Route: identity.Guard, ReaderSecretUID: brokerTestUID(50),
		Deployment: pairedRestoreRevision{UID: brokerTestUID(51), Generation: 1}, PodUID: brokerTestUID(53),
	}
	secret["metadata"].(object)["uid"] = guard.ReaderSecretUID
	resources["secrets/"+pairedFixtureGuardReaderSecret] = secret
	for index, policy := range pairedFixtureGuardPolicies(binding.Run, fixturePairedNamespace) {
		guard.Policies[index] = brokerTestUID(54 + index)
		policy["metadata"].(object)["uid"] = guard.Policies[index]
		policy["metadata"].(object)["generation"] = 1
		resources["ciliumnetworkpolicies.cilium.io/"+str(policy, "metadata", "name")] = policy
	}
	deployment := pairedFixtureGuardDeployment(binding.Run, fixturePairedNamespace, imported.Source.Image)
	deployment["metadata"].(object)["uid"] = guard.Deployment.UID
	deployment["metadata"].(object)["generation"] = guard.Deployment.Generation
	replica, pod := fixtureTestAvailable(deployment, brokerTestUID(52), guard.PodUID)
	resources["replicasets.apps/"+str(replica, "metadata", "name")] = replica
	resources["deployments.apps/"+pairedGuardWorkload.deployment] = deployment
	maps.Copy(f.resources, resources)
	return pairedFixtureReplayPrepareInput{Import: imported, Identity: identity, Guard: guard}, identityPod, pod
}

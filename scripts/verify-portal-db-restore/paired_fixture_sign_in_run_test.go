package main

// cspell:words ciliumnetworkpolicies networkpolicies readback serviceaccounts

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestRestoredSignInMountMaterialNamesOnlyTheFictionalInputs(t *testing.T) {
	run := fixturePairedRun
	entropy := make([]byte, 18)
	rand.Read(entropy)
	password := "Aa9!" + hex.EncodeToString(entropy)
	targets := [3]pairedEntryProbePod{
		{uid: brokerTestUID(1), address: "10.1.0.2"}, {uid: brokerTestUID(2), address: "10.1.0.3"}, {uid: brokerTestUID(3), address: "10.1.0.4"},
	}
	roots := [3]string{"gateway", "broker", "identity"}
	files, err := restoredSignInMountData(run, targets, roots, password)
	projection := restoredSignInInputProjection()
	if err != nil || len(files) != len(projection) || files["run-id"] != run || files["customer-password"] != password {
		t.Fatal("material did not bind to the fictional fixture")
	}
	for _, file := range projection {
		if files[str(file.(object), "key")] == "" {
			t.Fatal("the pod would see an incomplete or unplanned input")
		}
	}
	for index, listener := range pairedEntryListeners {
		if files[listener.workload.phase+".address"] != targets[index].address ||
			files[listener.workload.phase+"-ca.crt"] != roots[index] {
			t.Fatal("a listener did not receive its own address and trust root")
		}
	}
	wrongTargets := targets
	wrongTargets[0].address = "192.0.2.10"
	if got, err := restoredSignInMountData(run, wrongTargets, roots, password); err == nil || got != nil {
		t.Fatal("an address outside the private listener space was accepted")
	}
	wrongTargets[0].address = targets[1].address
	if got, err := restoredSignInMountData(run, wrongTargets, roots, password); err == nil || got != nil {
		t.Fatal("one address was accepted as two separate listeners")
	}
	if got, err := restoredSignInMountData(run, targets, [3]string{"one", "one", "three"}, password); err == nil || got != nil {
		t.Fatal("one root was accepted for two listeners")
	}
}

func TestRestoredSignInExecutionBindsTheProgramAndSuccessReceipt(t *testing.T) {
	run, source, podUID := fixturePairedRun, strings.Repeat("a", 40), brokerTestUID(42)
	program := []byte("fictional executable bytes")
	hash := sha256.Sum256(program)
	want := restoredSignInSuccess(run, source, podUID)
	for _, scenario := range []struct {
		name string
		edit func(*restoredSignInResult)
	}{
		{"expected result", nil},
		{"replacement pod", func(r *restoredSignInResult) { r.PodUID = brokerTestUID(43) }},
		{"different run", func(r *restoredSignInResult) { r.Run = "1" }},
		{"different source", func(r *restoredSignInResult) { r.Source = strings.Repeat("b", 40) }},
		{"missing positive control", func(r *restoredSignInResult) { r.ControlWorkspace = "" }},
		{"customer reached operators", func(r *restoredSignInResult) { r.OperatorAccessDenied = false }},
		{"removed account was admitted", func(r *restoredSignInResult) { r.RemovedRejected = false }},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			k := client{ctx: t.Context(), command: func(_ context.Context, args []string, input []byte) ([]byte, error) {
				expected := []string{"--namespace", fixturePairedNamespace, "exec", "--request-timeout=240s",
					"--stdin", "pod/" + pairedFixtureSignInProbe, "-c", "probe", "--",
					"sh", "-ec", restoredSignInExec, "fixture-sign-in", podUID, hex.EncodeToString(hash[:])}
				if len(args) < 3 || !slices.Equal(args[3:], expected) || !slices.Equal(input, program) {
					t.Fatal("the runner used different executable bytes, authority, or command")
				}
				response := want
				if scenario.edit != nil {
					scenario.edit(&response)
				}
				return json.Marshal(response)
			}}
			result, err := k.executeRestoredSignInProbe(run, source, podUID, program)
			if scenario.edit == nil {
				if err != nil || result != want {
					t.Fatalf("the bound success receipt failed: %v", err)
				}
			} else if err == nil || result != (restoredSignInResult{}) {
				t.Fatal("unbound proof produced a success receipt")
			}
		})
	}
}

func TestRestoredSignInShellRequiresTheAdmittedPodAndExecutableDigest(t *testing.T) {
	const payload = "#!/bin/sh\nprintf '%s\\n' \"$*\"\n"
	hash := sha256.Sum256([]byte(payload))
	digest := hex.EncodeToString(hash[:])
	uid := brokerTestUID(42)
	script := strings.Replace(restoredSignInExec, restoredSignInProgramDir, `"${FIXTURE_TEST_DIR:?}"`, 1)
	for _, tt := range []struct {
		name, podUID, digest string
		wantExecutable       bool
		wantSuccess          bool
	}{
		{"exact verified executable", uid, digest, true, true},
		{"replacement pod", brokerTestUID(43), digest, false, false},
		{"changed executable", uid, strings.Repeat("a", 64), false, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			command := exec.CommandContext(t.Context(), "sh", "-ec", script, "fixture-sign-in", uid, tt.digest)
			command.Env = append(os.Environ(), "FIXTURE_POD_UID="+tt.podUID, "FIXTURE_TEST_DIR="+dir)
			command.Stdin = strings.NewReader(payload)
			output, err := command.Output()
			if (err == nil) != tt.wantSuccess || tt.wantSuccess && strings.TrimSpace(string(output)) != "--probe-paired-fixture-sign-in" {
				t.Fatalf("the staging shell gave the wrong result: %v", err)
			}
			file, statErr := os.Stat(filepath.Join(dir, "verify-paired-fixture"))
			if (statErr == nil && file.Mode().Perm()&0100 != 0) != tt.wantExecutable {
				t.Fatal("the staging shell enabled an executable before its digest passed")
			}
		})
	}
}

func TestRestoredSignInReadinessFailureRetiresOwnedResourcesBeforeGrantingIngress(t *testing.T) {
	t.Run("all owned resources are removed", func(t *testing.T) { testRestoredSignInReadinessFailure(t, false) })
	t.Run("a replacement is preserved and cleanup failure is surfaced", func(t *testing.T) {
		testRestoredSignInReadinessFailure(t, true)
	})
}

func TestRestoredSignInPodReadbackAcceptsOnlyThePlannedPod(t *testing.T) {
	run, uid := fixturePairedRun, brokerTestUID(42)
	plan, err := restoredSignInPod(run, strings.Repeat("a", 40), "amd64")
	if err != nil {
		t.Fatal(err)
	}
	resource := restoredSignInResource{expected: plan, uid: uid}
	for _, trial := range []struct {
		name        string
		change      func(object)
		wantAllowed bool
	}{
		{name: "unchanged ready pod", wantAllowed: true},
		{name: "altered security context", change: func(spec object) {
			spec["securityContext"].(object)["runAsUser"] = 2000
		}},
		{name: "altered deadline", change: func(spec object) { spec["activeDeadlineSeconds"] = 600 }},
	} {
		t.Run(trial.name, func(t *testing.T) {
			live := normalizePairedFixture(t, plan)
			live["metadata"].(object)["uid"] = uid
			spec := live["spec"].(object)
			spec["nodeName"] = "fixture-worker"
			if trial.change != nil {
				trial.change(spec)
			}
			live["status"] = object{
				"phase": "Running", "podIP": "10.1.0.2",
				"conditions":        []any{object{"type": "Ready", "status": "True"}},
				"containerStatuses": []any{object{"name": "probe", "ready": true, "imageID": pairedEntryProbeImage}},
			}
			k := client{ctx: t.Context(), command: func(_ context.Context, args []string, _ []byte) ([]byte, error) {
				want := []string{"--namespace", fixturePairedNamespace, "get", "pods", "-o", "json"}
				if len(args) < 3 || !slices.Equal(args[3:], want) {
					t.Fatalf("unexpected Kubernetes read: %v", args)
				}
				return json.Marshal(object{"items": []any{live}})
			}}
			got, err := k.restoredSignInPodReadback(pairedRestoreBinding{Run: run}, &resource)
			if trial.wantAllowed {
				if err != nil || got.uid != uid || got.name != pairedFixtureSignInProbe {
					t.Fatalf("unchanged ready pod was refused: %v", err)
				}
			} else if err == nil || got != (pairedEntryProbePod{}) {
				t.Fatal("an altered pod was admitted")
			}
		})
	}
}

func testRestoredSignInReadinessFailure(t *testing.T, replacePod bool) {
	t.Helper()
	f := newPairedReplayEvidenceFixture(t)
	binding := f.proof.Binding
	live := heldFixtureTestPolicyObjects(binding)
	generated := generatedFixtureTestPolicies(t, binding)
	live = append(live, generated[:3]...)
	entry := pairedFixtureHeldEntryInput{
		Import:   pairedFixtureImportReceipt{Imported: true, Source: pairedFixtureSourceReceipt{Run: binding.Run}, Binding: binding},
		Identity: pairedFixtureIdentityStart{Binding: binding}, Broker: pairedFixtureBrokerStart{Binding: binding},
		Gateway: pairedFixtureGatewayStart{pairedFixturePortalStart: pairedFixturePortalStart{Binding: binding}},
	}
	source := strings.Repeat("a", 40)
	plan := restoredFixtureSignInPlan(binding.Run, f.digest)
	var err error
	plan.Probe, err = restoredSignInPod(binding.Run, source, "amd64")
	if err != nil {
		t.Fatal(err)
	}
	secret := pairedFixtureSecret(binding, fixturePairedNamespace, pairedFixtureSignInProbe, "Opaque", map[string]string{"run-id": binding.Run})
	observe := f.client.command
	objects := map[string]object{}
	var retired []string
	f.client.command = func(ctx context.Context, args []string, input []byte) ([]byte, error) {
		command := args[3:]
		if slices.Equal(command, []string{"--namespace", fixturePairedNamespace, "get", "networkpolicies.networking.k8s.io", "-o", "json"}) {
			return json.Marshal(object{"items": generated[3:]})
		}
		if slices.Equal(command, []string{"--namespace", fixturePairedNamespace, "get", "ciliumnetworkpolicies.cilium.io", "-o", "json"}) {
			return json.Marshal(object{"items": live})
		}
		if len(command) > 0 && command[0] == "create" {
			var created object
			if err := json.Unmarshal(input, &created); err != nil {
				t.Fatal(err)
			}
			kind := str(created, "kind")
			if kind == "CiliumNetworkPolicy" {
				t.Fatal("ingress was granted before the probe was admitted")
			}
			created["metadata"].(object)["uid"] = brokerTestUID(90 + len(objects))
			objects[strings.ToLower(kind)+"s"] = created
			return json.Marshal(created)
		}
		if len(command) > 1 && command[0] == "delete" {
			for kind, live := range objects {
				wantPath := "--raw=/api/v1/namespaces/" + fixturePairedNamespace + "/" + kind + "/" + pairedFixtureSignInProbe
				if command[1] == wantPath {
					var options object
					if err := json.Unmarshal(input, &options); err != nil || str(options, "preconditions", "uid") != str(live, "metadata", "uid") {
						t.Fatal("cleanup failed to carry the original UID precondition")
					}
					retired = append(retired, kind)
					delete(objects, kind)
					return nil, nil
				}
			}
			t.Fatal("an unowned resource was deleted")
		}
		if len(command) > 4 && command[2] == "wait" {
			if command[3] == "--for=condition=Ready" {
				if replacePod {
					objects["pods"]["metadata"].(object)["uid"] = brokerTestUID(99)
				}
				return nil, errRefused
			}
			if command[3] == "--for=delete" {
				return nil, nil
			}
		}
		if len(command) > 4 && command[2] == "get" && command[4] == pairedFixtureSignInProbe {
			if live := objects[command[3]]; live != nil {
				return json.Marshal(live)
			}
			return nil, nil
		}
		return observe(ctx, args, input)
	}
	result, err := f.client.runRestoredFixtureSignIn(binding.Run, source, entry, [3]pairedEntryProbePod{},
		plan, nil, secret, []byte("fixture"))
	if replacePod {
		var phase refusal
		if !errors.As(err, &phase) || phase.phase != "fixture-sign-in-cleanup-readback" || result != (restoredSignInResult{}) ||
			len(objects) != 1 || str(objects["pods"], "metadata", "uid") != brokerTestUID(99) ||
			!slices.Equal(retired, []string{"secrets", "serviceaccounts"}) {
			t.Fatalf("the replacement changed or cleanup failure was hidden: %v, retired %v", err, retired)
		}
		return
	}
	if err != (refusal{"fixture-sign-in-probe-ready"}) || result != (restoredSignInResult{}) ||
		len(objects) != 0 || !slices.Equal(retired, []string{"pods", "secrets", "serviceaccounts"}) {
		t.Fatalf("the failed check did not leave the entry hold and remove its owned resources: %v, retired %v", err, retired)
	}
}

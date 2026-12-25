package main

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestSignInCopyReadsBackAnAmbiguousFenceCreate(t *testing.T) {
	const uid = "a61cc896-ab5f-498f-b1fc-b55febb32b66"
	source := strings.Repeat("a", 40)
	run := "123"
	record := signInCopyRecord{Run: run, Source: source, AttemptRun: run, AttemptSource: source, Phase: "binding-create-requested"}
	journal := signInRecoveryConfigMap(t, record)
	policy := signInCopyFence(run, source, "system:serviceaccount:example:operator")
	want := benchmarkDenyBinding(text(policy, "metadata", "name"), "fe331818-e06a-4a46-889f-41ac49fcce72")
	valueObject(want, "metadata")["annotations"] = object{signInCopyOwner: run + ":" + source}
	var observed object
	var creates int
	c := client{context: "admin@prod", run: func(_ context.Context, data []byte, program string, args ...string) ([]byte, error) {
		if program == "git" {
			return []byte(source + "\trefs/heads/main\n"), nil
		}
		switch args[2] {
		case "get":
			if args[3] == "configmap" {
				return json.Marshal(journal)
			}
			if observed == nil {
				return nil, nil
			}
			return json.Marshal(observed)
		case "create":
			creates++
			if err := json.Unmarshal(data, &observed); err != nil {
				t.Fatal(err)
			}
			valueObject(observed, "metadata")["uid"], valueObject(observed, "metadata")["resourceVersion"] = uid, "8"
			return nil, errors.New("connection dropped after creation")
		default:
			t.Fatalf("unexpected API operation %q", args[2])
			return nil, nil
		}
	}}
	j := signInCopyJournal{c: c, object: journal, record: record}
	actual, err := j.readOrCreateFenceObject(t.Context(), keeperBindingKind, want, true)
	if err != nil || benchmarkIdentity(actual).UID != uid || creates != 1 {
		t.Fatalf("ambiguous create was not read back: %v", err)
	}
	actual, err = j.readOrCreateFenceObject(t.Context(), keeperBindingKind, want, true)
	if err != nil || benchmarkIdentity(actual).UID != uid || creates != 1 {
		t.Fatalf("owned live fence was recreated: %v", err)
	}
	observed = nil
	if _, err := j.readOrCreateFenceObject(t.Context(), keeperBindingKind, want, false); err == nil || creates != 1 {
		t.Fatal("recreated a journal-owned object whose recorded identity disappeared")
	}
}

func signInRecoveryConfigMap(t *testing.T, record signInCopyRecord) object {
	t.Helper()
	raw, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	return object{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": object{
			"name": signInCopyJournalName, "namespace": "longhorn-system", "uid": "fc234cb1-e992-4d08-9eb3-06c0882afc90",
			"resourceVersion": "17", "annotations": object{signInCopyOwner: record.Run + ":" + record.Source},
		},
		"data": object{"record": string(raw)},
	}
}

func TestSignInCopyQualifiesThePodOnlyAfterRecordingTheTarget(t *testing.T) {
	run, source := "123", strings.Repeat("a", 40)
	record := signInCopyRecord{
		Run: run, Source: source, AttemptRun: run, AttemptSource: source, Phase: "fence-installed",
	}
	cm := signInRecoveryConfigMap(t, record)
	var claim object
	var sequence []string
	c := client{context: "admin@prod", run: func(_ context.Context, data []byte, program string, args ...string) ([]byte, error) {
		if program == "git" {
			return []byte(source + "\trefs/heads/main\n"), nil
		}
		switch args[2] {
		case "get":
			if args[3] == "configmap" {
				return json.Marshal(cm)
			}
			if args[3] != "persistentvolumeclaim" || args[4] != signInCopyTarget || claim == nil {
				t.Fatal("the target must already exist when its identity is read")
			}
			sequence = append(sequence, "read target")
			return json.Marshal(claim)
		case "patch":
			var patch []object
			if err := json.Unmarshal(data, &patch); err != nil || len(patch) != 4 ||
				text(patch[2], "value") != text(cm, "data", "record") {
				t.Fatal("the next phase must compare the complete existing journal")
			}
			next := text(patch[3], "value")
			var saved signInCopyRecord
			if err := json.Unmarshal([]byte(next), &saved); err != nil {
				t.Fatal(err)
			}
			sequence = append(sequence, saved.Phase)
			valueObject(cm, "data")["record"] = next
			return []byte("configmap/" + signInCopyJournalName), nil
		case "create":
			if len(sequence) != 1 || sequence[0] != "target-create-requested" || claim != nil ||
				json.Unmarshal(data, &claim) != nil || text(claim, "kind") != "PersistentVolumeClaim" {
				t.Fatal("only the target claim may be created before the Pod dry-run")
			}
			meta := valueObject(claim, "metadata")
			meta["uid"], meta["resourceVersion"] = "ecb0bfc9-617e-4166-8d7f-598da66e429d", "20"
			sequence = append(sequence, "create target")
			return json.Marshal(claim)
		default:
			t.Fatalf("unexpected API operation %q", args[2])
			return nil, nil
		}
	}}
	j := signInCopyJournal{c: c, object: cm, record: record}
	held := errors.New("the exact Pod was refused by the serving API")
	_, _, _, err := j.createCopyAssets(t.Context(), signInCopyPod(run, source, "prod-worker-1", "fixture"), func(context.Context) error {
		sequence = append(sequence, "dry-run Pod")
		if j.record.Phase != "target-create-requested-confirmed" || j.record.Target != benchmarkIdentity(claim) {
			t.Fatal("the dry-run must use the recorded target claim")
		}
		return held
	})
	if !errors.Is(err, held) ||
		strings.Join(sequence, ", ") != "target-create-requested, create target, target-create-requested-confirmed, read target, dry-run Pod" ||
		j.record.Isolation != (benchmarkResource{}) || j.record.Gate != (benchmarkResource{}) || j.record.Pod != (benchmarkResource{}) {
		t.Fatalf("the refusal must preserve only the owned target and original fence: %v, %v", err, sequence)
	}
}

func TestSignInCopyContinuesOnlyATerminalPreTargetAttempt(t *testing.T) {
	record := signInCopyRecord{
		Run: "123", Source: strings.Repeat("a", 40), AttemptRun: "123", AttemptSource: strings.Repeat("a", 40),
		Confirmation: strings.Repeat("b", 64), Generation: "fixture", Node: "prod-worker-1", Phase: "fence-installed",
		Original: benchmarkResource{Name: "source", UID: "9804dc19-e347-4ba7-b405-6c8b7bca2df4"},
	}
	name := text(signInCopyFence(record.Run, record.Source, ""), "metadata", "name")
	record.Policy = benchmarkResource{Name: name, UID: "55ab4f0e-d09b-4c0a-a1ee-eb6bbd05a7d6"}
	record.Binding = benchmarkResource{Name: name, UID: "62136f91-2439-4c20-99e9-c91ece6cd9de"}
	want := record
	want.Run, want.Source, want.Phase = "124", strings.Repeat("c", 40), "qualified"
	for _, status := range []string{"in_progress", "completed"} {
		t.Run(status, func(t *testing.T) {
			cm := signInRecoveryConfigMap(t, record)
			writes := 0
			c := client{context: "admin@prod", run: func(_ context.Context, data []byte, program string, args ...string) ([]byte, error) {
				switch program {
				case "gh":
					if len(args) != 2 || !strings.HasSuffix(args[1], "/123/attempts/1") {
						t.Fatal("queried the wrong earlier attempt")
					}
					return json.Marshal(object{
						"status": status, "head_sha": record.Source, "head_branch": "main", "event": "workflow_dispatch",
						"path": ".github/workflows/prepare-longhorn-v2-node.yaml", "run_attempt": 1, "conclusion": "failure",
					})
				case "git":
					return []byte(want.Source + "\trefs/heads/main\n"), nil
				}
				switch args[2] {
				case "get":
					return json.Marshal(cm)
				case "patch":
					writes++
					var patch []object
					if err := json.Unmarshal(data, &patch); err != nil || len(patch) != 4 ||
						text(patch[2], "value") != text(cm, "data", "record") {
						t.Fatal("resume did not compare the existing journal")
					}
					valueObject(cm, "data")["record"] = text(patch[3], "value")
					return []byte("configmap/" + signInCopyJournalName), nil
				default:
					t.Fatal("unexpected Kubernetes operation")
					return nil, nil
				}
			}}
			j, err := openSignInCopyJournal(t.Context(), c, want)
			if status == "in_progress" {
				if err == nil || writes != 0 {
					t.Fatal("resumed activity still owned by an earlier attempt")
				}
				return
			}
			if err != nil || writes != 1 || j.record.Run != record.Run || j.record.Source != record.Source ||
				j.record.Original != record.Original || j.record.Policy != record.Policy || j.record.Binding != record.Binding ||
				j.record.AttemptRun != want.Run || j.mutationSource() != want.Source {
				t.Fatalf("resume did not preserve the exact custody and adopt current source: %v", err)
			}
		})
	}
}

func TestSignInCopyCleanupDoesNotDeleteAReplacement(t *testing.T) {
	record := signInCopyRecord{Run: "123", Source: strings.Repeat("a", 40), AttemptRun: "124", AttemptSource: strings.Repeat("b", 40)}
	copyPod := benchmarkResource{Name: "lh-sign-in-copy-123", Namespace: signInCopyNamespace, UID: "55ab4f0e-d09b-4c0a-a1ee-eb6bbd05a7d6"}
	for _, present := range []bool{false, true} {
		c := client{context: "admin@prod", run: func(_ context.Context, data []byte, program string, args ...string) ([]byte, error) {
			if data != nil || program != "kubectl" || args[2] != "get" {
				t.Fatal("presence or replacement checks must be read-only")
			}
			if !present {
				return nil, nil
			}
			return json.Marshal(object{
				"apiVersion": "v1", "kind": "Pod",
				"metadata": object{
					"name": copyPod.Name, "namespace": copyPod.Namespace, "uid": "57075766-d1a0-4eab-95c6-690bbc06db56",
					"resourceVersion": "8", "annotations": object{signInCopyOwner: record.Run + ":" + record.Source},
				},
			})
		}}
		j := signInCopyJournal{c: c, record: record}
		err := j.clearCopyAsset(t.Context(), "pod", "v1", "Pod", "/api/v1/namespaces/"+signInCopyNamespace+"/pods/", copyPod)
		if present != (err != nil) {
			t.Fatalf("unexpected cleanup verdict for replacement present=%v: %v", present, err)
		}
	}
}

func TestSignInCopyRetryPreservesTheExactTargetAndRejectsAnUnrecordedPod(t *testing.T) {
	run, source := "123", strings.Repeat("a", 40)
	claim := signInCopyClaim(run, source)
	valueObject(claim, "metadata")["uid"], valueObject(claim, "metadata")["resourceVersion"] = "ecda1580-9317-4e8d-a81c-44132e976a68", "13"
	for _, scenario := range []struct {
		name        string
		replacement bool
		foreignPod  bool
	}{
		{name: "owned target"},
		{name: "replaced target", replacement: true},
		{name: "unexpected pod", foreignPod: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			r := signInCopyRecord{Run: run, Source: source, Node: "prod-worker-1", Generation: "42",
				Phase: "copy-restart-requested", Target: benchmarkIdentity(claim)}
			if scenario.replacement {
				r.Target.UID = "9dbfd538-c7fc-4ed8-b12c-261b0265feb1"
			}
			c := client{context: "admin@prod", run: func(_ context.Context, data []byte, program string, args ...string) ([]byte, error) {
				if data != nil || program != "kubectl" || args[2] != "get" {
					t.Fatal("retry inventory must use only GETs")
				}
				if args[3] == "persistentvolumeclaim" {
					return json.Marshal(claim)
				}
				if args[3] == "pod" && scenario.foreignPod {
					pod := signInCopyPod(run, source, r.Node, r.Generation)
					valueObject(pod, "metadata")["uid"] = "5eaef277-16af-4bd0-8d61-f5b46d86c368"
					valueObject(pod, "metadata")["resourceVersion"] = "17"
					return json.Marshal(pod)
				}
				return nil, nil
			}}
			j := signInCopyJournal{c: c, record: r}
			assets, err := j.inspectCopyRetryAssets(t.Context())
			if scenario.replacement || scenario.foreignPod {
				if err == nil {
					t.Fatal("retry selected an object outside recorded custody")
				}
			} else if err != nil || assets.Target != r.Target || assets.Pod != (benchmarkResource{}) {
				t.Fatalf("the existing target cannot be reused safely: %v", err)
			}
		})
	}
}

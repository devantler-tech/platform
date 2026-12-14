package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestPairedReplayProofRequiresTheExactCompletedJob(t *testing.T) {
	for _, trial := range []struct {
		name string
		edit func(*pairedReplayEvidenceFixture)
	}{
		{"replaced job", func(f *pairedReplayEvidenceFixture) {
			f.job["metadata"].(object)["uid"] = "10000000-0000-4000-8000-000000000009"
		}},
		{"job generation changed", func(f *pairedReplayEvidenceFixture) { f.job["metadata"].(object)["generation"] = 2 }},
		{"job running", func(f *pairedReplayEvidenceFixture) { f.job["status"].(object)["active"] = 1 }},
		{"job failed", func(f *pairedReplayEvidenceFixture) { f.job["status"].(object)["failed"] = 1 }},
		{"job incomplete", func(f *pairedReplayEvidenceFixture) { delete(f.job, "status") }},
		{"job allowed retry", func(f *pairedReplayEvidenceFixture) { f.job["spec"].(object)["backoffLimit"] = 1 }},
		{"job runs another command", func(f *pairedReplayEvidenceFixture) {
			value(f.job, "spec", "template", "spec", "containers").([]any)[0].(object)["command"] = []any{"/app/other"}
		}},
		{"job substituted its replay projection", func(f *pairedReplayEvidenceFixture) {
			volumes := value(f.job, "spec", "template", "spec", "volumes").([]any)
			volumes[1].(object)["secret"].(object)["secretName"] = "different-replay-input"
		}},
		{"job substituted its pod selector", func(f *pairedReplayEvidenceFixture) {
			labels := value(f.job, "spec", "template", "metadata", "labels").(object)
			labels[ownerKey] = "9999"
		}},
		{"additional job pod", func(f *pairedReplayEvidenceFixture) { f.extraPod = true }},
		{"foreign pod", func(f *pairedReplayEvidenceFixture) { delete(f.pod["metadata"].(object), "ownerReferences") }},
		{"wrong executed image", func(f *pairedReplayEvidenceFixture) {
			f.status()["imageID"] = "ghcr.io/devantler-tech/business-site@sha256:" + strings.Repeat("b", 64)
		}},
		{"alternate pod command", func(f *pairedReplayEvidenceFixture) {
			value(f.pod, "spec", "containers").([]any)[0].(object)["args"] = []any{"--listen"}
		}},
		{"admitted pod changed the input mount", func(f *pairedReplayEvidenceFixture) {
			replay := value(f.pod, "spec", "containers").([]any)[0].(object)
			replay["volumeMounts"].([]any)[1].(object)["subPath"] = "different-replay-input"
		}},
		{"admitted pod has an extra credential", func(f *pairedReplayEvidenceFixture) {
			spec := f.pod["spec"].(object)
			spec["automountServiceAccountToken"] = true
		}},
		{"admitted pod gained host networking", func(f *pairedReplayEvidenceFixture) {
			f.pod["spec"].(object)["hostNetwork"] = true
		}},
		{"restarted pod", func(f *pairedReplayEvidenceFixture) { f.status()["restartCount"] = 1 }},
		{"process failure", func(f *pairedReplayEvidenceFixture) {
			value(f.status(), "state", "terminated").(object)["exitCode"] = 1
		}},
		{"wrong journal", func(f *pairedReplayEvidenceFixture) { f.proof.JournalScope = strings.Repeat("c", 64) }},
		{"changed expected route", func(f *pairedReplayEvidenceFixture) { f.proof.Binding.IdentityService.ResourceVersion = "17" }},
		{"missing replay projection", func(f *pairedReplayEvidenceFixture) { delete(f.resources, "secrets/customer-removal-replay") }},
		{"projection replaced after logs", func(f *pairedReplayEvidenceFixture) {
			f.afterLog = func() {
				f.resources["secrets/customer-removal-replay"]["data"].(object)["database.dsn"] = "cmVwbGFjZWQtZGF0YWJhc2U="
			}
		}},
		{"extra log", func(f *pairedReplayEvidenceFixture) { f.log += "unexpected line\n" }},
		{"route replaced after logs", func(f *pairedReplayEvidenceFixture) {
			f.afterLog = func() { f.resources[identityServiceKey]["metadata"].(object)["resourceVersion"] = "17" }
		}},
		{"pod replaced after logs", func(f *pairedReplayEvidenceFixture) {
			f.afterLog = func() { f.pod["metadata"].(object)["uid"] = "10000000-0000-4000-8000-000000000009" }
		}},
		{"job replaced after logs", func(f *pairedReplayEvidenceFixture) {
			f.afterLog = func() { f.job["metadata"].(object)["uid"] = "10000000-0000-4000-8000-000000000009" }
		}},
		{"exact held replay succeeded", nil},
	} {
		t.Run(trial.name, func(t *testing.T) {
			f := newPairedReplayEvidenceFixture(t)
			if trial.edit != nil {
				trial.edit(f)
			}
			receipt, err := f.client.verifyPairedReplay(fixturePairedRun, f.proof)
			if trial.edit != nil {
				if err == nil || receipt != "" {
					t.Fatal("foreign, incomplete or changed replay received a success receipt")
				}
				return
			}
			if err != nil || receipt != f.digest || f.logsRead != 1 {
				t.Fatalf("the exact held replay was not verified: %v", err)
			}
		})
	}
}

type pairedReplayEvidenceFixture struct {
	client    client
	proof     pairedReplayProof
	job       object
	pod       object
	resources map[string]object
	extraPod  bool
	log       string
	digest    string
	logsRead  int
	afterLog  func()
}

func (f *pairedReplayEvidenceFixture) status() object {
	return value(f.pod, "status", "containerStatuses").([]any)[0].(object)
}

func newPairedReplayEvidenceFixture(t *testing.T) *pairedReplayEvidenceFixture {
	t.Helper()
	const ns = fixturePairedNamespace
	const podName = "replay-customer-removals-ab123"
	const jobUID = "10000000-0000-4000-8000-000000000007"
	const podUID = "10000000-0000-4000-8000-000000000008"
	authority, resources := pairedHoldEvidenceFixture(t)
	image := "ghcr.io/devantler-tech/business-site@sha256:" + strings.Repeat("a", 64)
	job, err := pairedReplayJobPlan(fixturePairedRun, image)
	if err != nil {
		t.Fatal(err)
	}
	meta := job["metadata"].(object)
	meta["uid"], meta["generation"] = jobUID, 1
	job["status"] = object{"succeeded": 1, "conditions": []any{object{"type": "Complete", "status": "True"}}}
	podMeta := metadata(podName, ns, fixturePairedRun)
	podMeta["uid"] = podUID
	podLabels := podMeta["labels"].(object)
	podLabels["batch.kubernetes.io/controller-uid"] = jobUID
	podLabels["app.kubernetes.io/component"] = "customer-removal-replay"
	podMeta["ownerReferences"] = []any{object{"apiVersion": "batch/v1", "kind": "Job", "name": pairedReplayJobName, "uid": jobUID, "controller": true}}
	pod := object{
		"apiVersion": "v1", "kind": "Pod", "metadata": podMeta,
		"spec": normalizePairedFixture(t, value(job, "spec", "template", "spec").(object)),
		"status": object{"phase": "Succeeded", "containerStatuses": []any{object{
			"name": "replay", "imageID": image, "restartCount": 0,
			"state": object{"terminated": object{"exitCode": 0, "reason": "Completed"}},
		}}},
	}
	f := &pairedReplayEvidenceFixture{job: job, pod: pod, resources: resources}
	f.client = client{ctx: t.Context(), command: func(_ context.Context, args []string, input []byte) ([]byte, error) {
		if len(args) > 5 && args[3] == "--namespace" && args[4] == ns {
			request := args[5:]
			if reflect.DeepEqual(request, []string{"get", "pods", "--selector=batch.kubernetes.io/controller-uid=" + jobUID, "-o", "json"}) {
				pods := []any{f.pod}
				if f.extraPod {
					pods = append(pods, f.pod)
				}
				return json.Marshal(object{"items": pods})
			}
			if reflect.DeepEqual(request, []string{"logs", podName, "--container=replay", "--limit-bytes=160"}) {
				f.logsRead++
				if f.afterLog != nil {
					f.afterLog()
				}
				return []byte(f.log), nil
			}
		}
		kind, name := pairedFixtureRead(t, args, input, ns)
		switch kind + "/" + name {
		case "jobs.batch/" + pairedReplayJobName:
			return json.Marshal(f.job)
		case "pods/" + podName:
			return json.Marshal(f.pod)
		default:
			if resource, ok := f.resources[kind+"/"+name]; ok {
				return json.Marshal(resource)
			}
			return nil, nil
		}
	}}
	binding, err := f.client.bindPairedRestore(fixturePairedRun, authority)
	if err != nil {
		t.Fatal(err)
	}
	const inputUID = "10000000-0000-4000-8000-000000000066"
	journal := fixtureReplayJournal{
		Account: strings.Repeat("a", 32), Bucket: "fictional-journal", Namespace: ns,
		pairedFixtureJournalCredential: pairedFixtureJournalCredential{Access: "fictional-storage-access", Secret: "fictional-storage-secret"},
		IndexKey:                       strings.Repeat("b", 64), EnvelopeKey: strings.Repeat("c", 64),
	}
	journalData, err := json.Marshal(journal)
	if err != nil {
		t.Fatal(err)
	}
	secret := pairedFixtureSecret(binding, ns, "customer-removal-replay", "Opaque", map[string]string{
		"replay.json": "fixture projection", "database.dsn": "held database connection", "database-ca.crt": "fixture PostgreSQL public CA",
		"provider-ca.crt": "fixture provider public CA", "provider-guard.json": "fixture reader",
		"provider-writer.json": "fictional organization-scoped writer", "journal.json": string(journalData),
	})
	secret["metadata"].(object)["uid"] = inputUID
	f.resources["secrets/customer-removal-replay"] = secret
	encoded, err := json.Marshal(secret["data"])
	if err != nil {
		t.Fatal(err)
	}
	scope := pairedPolicyDigest([]byte(journal.Account + "/" + journal.Bucket + "/" + journal.Namespace))
	f.proof = pairedReplayProof{
		Binding: binding, Job: pairedRestoreRevision{UID: jobUID, Generation: 1}, Image: image, JournalScope: scope,
		Inputs: pairedReplayInputs{UID: inputUID, SHA256: pairedPolicyDigest(encoded)},
	}
	canonical, err := json.Marshal(binding)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(append(canonical, scope...))
	f.digest = hex.EncodeToString(digest[:])
	f.log = "customer removal replay verified " + f.digest + "\n"
	return f
}

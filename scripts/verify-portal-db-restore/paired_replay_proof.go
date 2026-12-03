package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"reflect"
	"regexp"
)

const replayControllerUID = "batch.kubernetes.io/controller-uid"

var (
	pairedReplayPodName = regexp.MustCompile(`^replay-customer-removals-[a-z0-9]{5,10}$`)
	pairedReplaySHA256  = regexp.MustCompile(`^[a-f0-9]{64}$`)
)

// The protected caller records the binding before launch and the Job identity
// returned by Create. The image must come from its verified runtime publication.
type pairedReplayProof struct {
	Binding      pairedRestoreBinding  `json:"binding"`
	Job          pairedRestoreRevision `json:"job"`
	Image        string                `json:"image"`
	JournalScope string                `json:"journalScopeSha256"`
}

func readPairedReplayProof(input io.Reader) (pairedReplayProof, error) {
	var proof pairedReplayProof
	if !readPairedRestoreInput(input, &proof) || !proof.valid(proof.Binding.Run) {
		return pairedReplayProof{}, errRefused
	}
	return proof, nil
}

func (p pairedReplayProof) valid(run string) bool {
	return digits.MatchString(run) && p.Binding.Run == run && p.Job.valid() &&
		uuid.MatchString(p.Job.UID) && pairedReplayImage.MatchString(p.Image) &&
		pairedReplaySHA256.MatchString(p.JournalScope) && pairedReplaySHA256.MatchString(p.Binding.PolicySHA256)
}

// Verification is read-only. The authentic Job logs must match the receipt
// derived from the exact held restore and its independently registered journal.
// Check the Job, pod and held resources again before returning clearance.
func (k client) verifyPairedReplay(run string, proof pairedReplayProof) (string, error) {
	if !proof.valid(run) || !k.matchesPairedRestoreBinding(proof.Binding) {
		return "", errRefused
	}
	ns := pairedRestoreNamespace + run
	if !k.pairedReplayJobCompleted(run, ns, proof) {
		return "", errRefused
	}
	pod, err := k.completedPairedReplayPod(run, ns, proof)
	if err != nil {
		return "", err
	}
	name, uid := str(pod, "metadata", "name"), str(pod, "metadata", "uid")
	data, err := k.call(ns, nil, "logs", name, "--container=replay", "--limit-bytes=160")
	if err != nil {
		return "", errRefused
	}
	binding, err := json.Marshal(proof.Binding)
	if err != nil {
		return "", errRefused
	}
	sum := sha256.Sum256(append(binding, proof.JournalScope...))
	receipt := hex.EncodeToString(sum[:])
	if !bytes.Equal(data, []byte("customer removal replay verified "+receipt+"\n")) {
		return "", errRefused
	}
	current, err := k.get(ns, "pods", name)
	if err != nil || str(current, "metadata", "uid") != uid || !pairedReplayPodCompleted(current, run, ns, proof) ||
		!k.pairedReplayJobCompleted(run, ns, proof) || !k.matchesPairedRestoreBinding(proof.Binding) {
		return "", errRefused
	}
	return receipt, nil
}

func (k client) matchesPairedRestoreBinding(binding pairedRestoreBinding) bool {
	authority := pairedRestoreAuthority{
		NamespaceUID: binding.NamespaceUID, Policy: binding.Policy, Portal: binding.Portal, Identity: binding.Identity,
	}
	current, err := k.bindPairedRestore(binding.Run, authority)
	return err == nil && current == binding
}

func (k client) pairedReplayJobCompleted(run, namespace string, proof pairedReplayProof) bool {
	job, err := k.get(namespace, "jobs.batch", pairedReplayJobName)
	return err == nil && pairedReplayJobMatches(job, run, namespace, proof) && ready(job, "Complete") && !ready(job, "Failed") &&
		number(job, "status", "succeeded") == 1 && number(job, "status", "active") == 0 && number(job, "status", "failed") == 0
}

func pairedReplayJobMatches(job object, run, namespace string, proof pairedReplayProof) bool {
	spec, _ := value(job, "spec", "template", "spec").(object)
	return matchesPairedResource(job, "batch/v1", "Job", run, namespace, pairedReplayJobName) && proof.Job.matches(job) &&
		number(job, "spec", "parallelism") == 1 && number(job, "spec", "completions") == 1 &&
		value(job, "spec", "backoffLimit") == float64(0) && pairedReplayInstructions(spec, proof.Image)
}

func (k client) completedPairedReplayPod(run, namespace string, proof pairedReplayProof) (object, error) {
	data, err := k.call(namespace, nil, "get", "pods", "--selector="+replayControllerUID+"="+proof.Job.UID, "-o", "json")
	var pods struct {
		Items []object `json:"items"`
	}
	if err != nil || json.Unmarshal(data, &pods) != nil || len(pods.Items) != 1 || !pairedReplayPodCompleted(pods.Items[0], run, namespace, proof) {
		return nil, errRefused
	}
	return pods.Items[0], nil
}

func pairedReplayPodCompleted(pod object, run, namespace string, proof pairedReplayProof) bool {
	name := str(pod, "metadata", "name")
	podSpec, _ := pod["spec"].(object)
	statuses, _ := value(pod, "status", "containerStatuses").([]any)
	if !matchesPairedResource(pod, "v1", "Pod", run, namespace, name) || !pairedReplayPodName.MatchString(name) ||
		!uuid.MatchString(str(pod, "metadata", "uid")) || str(pod, "metadata", "labels", replayControllerUID) != proof.Job.UID ||
		str(pod, "metadata", "labels", "app.kubernetes.io/component") != "customer-removal-replay" ||
		str(pod, "status", "phase") != "Succeeded" || len(statuses) != 1 ||
		!pairedReplayInstructions(podSpec, proof.Image) || !pairedReplayOwnsPod(pod, proof.Job.UID) {
		return false
	}
	status, _ := statuses[0].(object)
	return str(status, "name") == "replay" && str(status, "imageID") == proof.Image &&
		value(status, "restartCount") == float64(0) && value(status, "state", "terminated", "exitCode") == float64(0) &&
		str(status, "state", "terminated", "reason") == "Completed"
}

func pairedReplayInstructions(spec object, image string) bool {
	containers, _ := spec["containers"].([]any)
	if str(spec, "serviceAccountName") != pairedRestoreReader || str(spec, "restartPolicy") != "Never" ||
		len(containers) != 1 || value(spec, "initContainers") != nil {
		return false
	}
	replay, _ := containers[0].(object)
	return str(replay, "name") == "replay" && str(replay, "image") == image &&
		replay["command"] == nil && reflect.DeepEqual(replay["args"], []any{"--replay-customer-removals-projection", pairedReplayInputDir + "/" + pairedReplayInput})
}

func pairedReplayOwnsPod(pod object, jobUID string) bool {
	owners, _ := value(pod, "metadata", "ownerReferences").([]any)
	for _, item := range owners {
		owner, _ := item.(object)
		if owner["controller"] == true {
			return str(owner, "apiVersion") == "batch/v1" && str(owner, "kind") == "Job" &&
				str(owner, "name") == pairedReplayJobName && str(owner, "uid") == jobUID
		}
	}
	return false
}

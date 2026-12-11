package main

// cspell:words automount ciliumnetworkpolicies readback serviceaccounts

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"time"
)

type pairedFixtureSignInVerification struct {
	restoredSignInResult
	ReplayReceipt string `json:"replayReceipt"`
	Resealed      bool   `json:"resealed"`
}

func (k client) verifyRestoredFixtureSignIn(run, source, arch string, input pairedFixturePostReplayEntryInput, archives *os.Root, program []byte) (pairedFixtureSignInVerification, error) {
	plan, err := k.planRestoredFixtureSignIn(run, source, arch, input, archives)
	if err != nil {
		return pairedFixtureSignInVerification{}, err
	}
	baseline, err := k.pairedFixturePostReplayPolicies(run, input)
	if err != nil {
		return pairedFixtureSignInVerification{}, err
	}
	baseline[0]["metadata"].(object)["uid"] = input.ProbePolicyUID
	targets, err := k.fixtureEntryTargets(input.Entry)
	if err != nil {
		return pairedFixtureSignInVerification{}, err
	}
	secret, err := k.restoredSignInInputs(input.Entry, archives, targets)
	if err != nil {
		return pairedFixtureSignInVerification{}, err
	}
	result, err := k.runRestoredFixtureSignIn(run, source, input.Entry, targets, plan, baseline, secret, program)
	if err != nil {
		return pairedFixtureSignInVerification{}, err
	}
	if err := k.verifyPairedFixturePostReplayHold(run, input, archives); err != nil {
		return pairedFixtureSignInVerification{}, err
	}
	return pairedFixtureSignInVerification{result, plan.Receipt, true}, nil
}

func (k client) runRestoredFixtureSignIn(run, source string, entry pairedFixtureHeldEntryInput, targets [3]pairedEntryProbePod,
	plan pairedFixtureSignInPlan, baseline []object, secret object, program []byte,
) (result restoredSignInResult, resultErr error) {
	binding := entry.Import.Binding
	namespace := pairedRestoreNamespace + run
	if !entry.bound(run) || !k.matchesPairedFixtureHeldNetwork(binding, baseline...) {
		return restoredSignInResult{}, refusal{"fixture-sign-in-before-probe"}
	}
	resources := restoredSignInResources(plan, secret)
	defer func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(k.ctx), 45*time.Second)
		defer cancel()
		cleanup := k
		cleanup.ctx = ctx
		if err := cleanup.retireRestoredSignInResources(binding, resources); err != nil {
			// The first refusal is the one the protected command reports.
			result, resultErr = restoredSignInResult{}, errors.Join(err, resultErr)
		}
	}()
	resourcesToStart := resources[:3]
	for _, resource := range resourcesToStart {
		if err := k.createRestoredSignInResource(binding, resource); err != nil {
			return restoredSignInResult{}, err
		}
	}
	probe := resourcesToStart[2]
	if _, err := k.call(namespace, nil, "wait", "--for=condition=Ready", "pod/"+pairedFixtureSignInProbe, "--timeout=90s"); err != nil {
		return restoredSignInResult{}, refusal{"fixture-sign-in-probe-ready"}
	}
	admitted, err := k.restoredSignInPodReadback(binding, probe)
	if err != nil {
		return restoredSignInResult{}, err
	}
	policies := append([]object(nil), baseline...)
	bound := func() bool {
		again, err := k.restoredSignInPodReadback(binding, probe)
		current, targetErr := k.fixtureEntryTargets(entry)
		return err == nil && again == admitted && targetErr == nil && current == targets &&
			k.restoredSignInResourceReadback(binding, resourcesToStart[0]) &&
			k.restoredSignInResourceReadback(binding, resourcesToStart[1]) &&
			k.matchesPairedFixtureHeldNetwork(binding, policies...)
	}
	if !bound() {
		return restoredSignInResult{}, refusal{"fixture-sign-in-before-policy"}
	}
	for _, resource := range resources[3:] {
		if !k.matchesPairedFixtureHeldNetwork(binding, policies...) {
			return restoredSignInResult{}, refusal{"fixture-sign-in-policy-inventory"}
		}
		if err := k.createRestoredSignInResource(binding, resource); err != nil {
			return restoredSignInResult{}, err
		}
		policies = append(policies, resource.expected)
	}
	if !bound() {
		return restoredSignInResult{}, refusal{"fixture-sign-in-before-execution"}
	}
	result, err = k.executeRestoredSignInProbe(run, source, admitted.uid, program)
	if err != nil {
		return restoredSignInResult{}, err
	}
	if !bound() {
		return restoredSignInResult{}, refusal{"fixture-sign-in-after-execution"}
	}
	return result, nil
}

type restoredSignInResource struct {
	expected object
	group    string
	plural   string
	uid      string
}

func restoredSignInResources(plan pairedFixtureSignInPlan, secret object) []*restoredSignInResource {
	resources := []*restoredSignInResource{
		{expected: plan.ServiceAccount, group: "/api/v1", plural: "serviceaccounts"},
		{expected: secret, group: "/api/v1", plural: "secrets"},
		{expected: plan.Probe, group: "/api/v1", plural: "pods"},
	}
	for _, policy := range plan.Policies {
		resources = append(resources, &restoredSignInResource{expected: policy, group: "/apis/cilium.io/v2", plural: "ciliumnetworkpolicies"})
	}
	return resources
}

func (r *restoredSignInResource) name() string { return str(r.expected, "metadata", "name") }

func (r *restoredSignInResource) resourceType() string {
	if r.plural == "ciliumnetworkpolicies" {
		return r.plural + ".cilium.io"
	}
	return r.plural
}

func (k client) createRestoredSignInResource(binding pairedRestoreBinding, resource *restoredSignInResource) error {
	namespace := pairedRestoreNamespace + binding.Run
	if !k.matchesPairedRestoreBinding(binding) {
		return refusal{"fixture-sign-in-resource-binding"}
	}
	created, err := k.create(resource.expected)
	uid := str(created, "metadata", "uid")
	if err != nil || !distinctPairedResourceUIDs(binding.NamespaceUID, binding.Policy.UID, uid) ||
		!matchesPairedResource(created, str(resource.expected, "apiVersion"), str(resource.expected, "kind"), binding.Run, namespace, resource.name()) {
		return refusal{"fixture-sign-in-resource-create"}
	}
	resource.uid = uid
	if resource.plural == "ciliumnetworkpolicies" {
		resource.expected["metadata"].(object)["uid"] = uid
	}
	if resource.plural != "pods" && !k.restoredSignInResourceReadback(binding, resource) {
		return refusal{"fixture-sign-in-resource-readback"}
	}
	return nil
}

func (k client) restoredSignInResourceReadback(binding pairedRestoreBinding, resource *restoredSignInResource) bool {
	namespace := pairedRestoreNamespace + binding.Run
	live, err := k.get(namespace, resource.resourceType(), resource.name())
	if err != nil || !matchesPairedResource(live, str(resource.expected, "apiVersion"), str(resource.expected, "kind"), binding.Run, namespace, resource.name()) ||
		str(live, "metadata", "uid") != resource.uid {
		return false
	}
	switch resource.plural {
	case "ciliumnetworkpolicies":
		return matchesFixturePolicy(live, resource.expected, binding, namespace, resource.uid)
	case "secrets":
		return matchesFixtureSecret(resource.expected, live, binding, namespace, resource.uid)
	case "serviceaccounts":
		tokens, _ := live["secrets"].([]any)
		pull, _ := live["imagePullSecrets"].([]any)
		return live["automountServiceAccountToken"] == false && len(tokens) == 0 && len(pull) == 0
	default:
		return false
	}
}

func (k client) restoredSignInPodReadback(binding pairedRestoreBinding, resource *restoredSignInResource) (pairedEntryProbePod, error) {
	namespace := pairedRestoreNamespace + binding.Run
	pods, err := k.fixtureWorkloadPods(binding.Run, namespace, pairedFixtureSignInProbe)
	if err != nil || len(pods) != 1 {
		return pairedEntryProbePod{}, refusal{"fixture-sign-in-probe-count"}
	}
	live := pods[0]
	pod := addressedPairedEntryPod(live, namespace, binding.Run, resource.uid)
	spec, _ := live["spec"].(object)
	// Match the numeric types returned by the Kubernetes JSON API.
	raw, err := json.Marshal(resource.expected["spec"])
	var expected object
	if err != nil || json.Unmarshal(raw, &expected) != nil || expected == nil {
		return pairedEntryProbePod{}, refusal{"fixture-sign-in-probe-plan"}
	}
	if pod.name != resource.name() ||
		str(live, "metadata", "labels", "app.kubernetes.io/component") != pairedFixtureSignInProbe ||
		spec["serviceAccountName"] != pairedFixtureSignInProbe || spec["restartPolicy"] != "Never" ||
		spec["activeDeadlineSeconds"] != expected["activeDeadlineSeconds"] ||
		spec["terminationGracePeriodSeconds"] != expected["terminationGracePeriodSeconds"] ||
		!reflect.DeepEqual(spec["nodeSelector"], expected["nodeSelector"]) || spec["imagePullSecrets"] != nil ||
		!matchesHeldFixturePod(spec, expected) || !fixtureContainersReady(live, expected, "probe") {
		return pairedEntryProbePod{}, refusal{"fixture-sign-in-probe-binding"}
	}
	return pod, nil
}

func (k client) retireRestoredSignInResources(binding pairedRestoreBinding, resources []*restoredSignInResource) error {
	namespace := pairedRestoreNamespace + binding.Run
	var result error
	for i := len(resources) - 1; i >= 0; i-- {
		resource := resources[i]
		if resource.uid == "" {
			continue
		}
		if !k.matchesPairedRestoreBinding(binding) {
			return refusal{"fixture-sign-in-cleanup-binding"}
		}
		live, err := k.get(namespace, resource.resourceType(), resource.name())
		if err != nil || live != nil && str(live, "metadata", "uid") != resource.uid {
			result = refusal{"fixture-sign-in-cleanup-readback"}
			continue
		}
		if live == nil {
			continue
		}
		path := resource.group + "/namespaces/" + namespace + "/" + resource.plural + "/" + resource.name()
		if err := k.deleteRestoreObject(path, resource.uid); err != nil {
			result = refusal{"fixture-sign-in-cleanup-delete"}
			continue
		}
		if _, err := k.call(namespace, nil, "wait", "--for=delete", resource.resourceType()+"/"+resource.name(), "--timeout=15s"); err != nil {
			result = refusal{"fixture-sign-in-cleanup-timeout"}
			continue
		}
		if live, err := k.get(namespace, resource.resourceType(), resource.name()); err != nil || live != nil {
			result = refusal{"fixture-sign-in-cleanup-presence"}
		}
	}
	return result
}

package main

import (
	"bytes"
	"encoding/json"
	"net"
	"strconv"
	"time"

	"github.com/devantler-tech/platform/internal/hubblepolicy"
)

const (
	pairedEntryProbeName      = "fixture-held-entry-probe"
	pairedPostReplayProbeName = "fixture-post-replay-entry-probe"
	pairedEntryProbeImage     = "docker.io/curlimages/curl:8.22.0@sha256:58adaa4e8dca9c988bae2aba4ab3434a0bb2da16bbe3f92dec39ec7785166777"
	pairedEntryClockTolerance = 2 * time.Second
	pairedEntryCurl           = `status=0
curl --noproxy '*' --silent --connect-timeout 2 --max-time 3 --output /dev/null "$1" || status=$?
printf 'FIXTURE_ENTRY_CURL=%d\n' "$status"`
)

var pairedEntryListeners = [...]struct {
	workload pairedFixtureWorkload
	port     uint16
}{
	{pairedGatewayWorkload, pairedFixtureGatewayPort},
	{pairedBrokerWorkload, pairedFixtureBrokerPort},
	{pairedIdentityWorkload, pairedProviderPort},
}

type pairedFixtureHeldEntryInput struct {
	Import   pairedFixtureImportReceipt `json:"import"`
	Identity pairedFixtureIdentityStart `json:"identity"`
	Broker   pairedFixtureBrokerStart   `json:"broker"`
	Gateway  pairedFixtureGatewayStart  `json:"gateway"`
}

type pairedEntryProbePod struct{ name, uid, address, node string }

func pairedFixtureEntryProbePlan(run string) [2]object {
	namespace := pairedRestoreNamespace + run
	selector := object{ownerKey: run, "app.kubernetes.io/component": pairedEntryProbeName}
	meta := metadata(pairedEntryProbeName, namespace, run)
	meta["labels"] = selector
	pod := restrictedFixturePod(1000)
	pod["restartPolicy"], pod["activeDeadlineSeconds"] = "Never", float64(300)
	pod["containers"] = []any{object{
		"name": "probe", "image": pairedEntryProbeImage, "command": []any{"sleep", "300"},
		"securityContext": restrictedFixtureContainer(), "resources": pairedFixtureWebResources(),
	}}
	egress := make([]any, 0, len(pairedEntryListeners))
	for _, entry := range pairedEntryListeners {
		destination := object{ownerKey: run, "app.kubernetes.io/component": entry.workload.component}
		egress = append(egress, object{"toEndpoints": []any{object{"matchLabels": destination}}, "toPorts": pairedTCPPorts(int(entry.port))})
	}
	return [2]object{
		{"apiVersion": "v1", "kind": "Pod", "metadata": meta, "spec": pod},
		pairedNetworkPolicy("fixture-entry-probe-egress", namespace, run, selector, "egress", egress),
	}
}

func (input pairedFixtureHeldEntryInput) bound(run string) bool {
	binding := input.Import.Binding
	return digits.MatchString(run) && input.Import.Imported && input.Import.Source.Run == run && binding.Run == run &&
		binding == input.Identity.Binding && binding == input.Broker.Binding && binding == input.Gateway.Binding &&
		input.Import.Guard == input.Identity.Guard
}

func (k client) verifyPairedFixtureEntryHold(run string, input pairedFixtureHeldEntryInput) (string, error) {
	binding := input.Import.Binding
	if !input.bound(run) || !k.matchesPairedFixtureHeldNetwork(binding) {
		return "", refusal{"fixture-entry-hold-binding"}
	}
	targets, err := k.fixtureEntryTargets(input)
	if err != nil {
		return "", err
	}
	resources := pairedFixtureEntryProbePlan(run)
	workload := pairedFixtureWorkload{phase: "entry-probe"}
	policyUID, err := k.installHeldFixturePolicy(binding, workload, resources[1])
	if err != nil {
		return "", refusal{"fixture-entry-probe-policy"}
	}
	if err := k.probePairedFixtureEntryListeners(input, targets, resources[0], policyUID, []object{resources[1]}); err != nil {
		return "", err
	}
	return policyUID, nil
}

func (k client) probePairedFixtureEntryListeners(input pairedFixtureHeldEntryInput, targets [3]pairedEntryProbePod,
	plan object, policyUID string, policies []object,
) error {
	binding := input.Import.Binding
	run, ns := binding.Run, pairedRestoreNamespace+binding.Run
	probePolicy := policies[0]
	held := func() error {
		if err := k.checkHeldFixturePolicy(binding, probePolicy, policyUID); err != nil {
			return err
		}
		return k.checkPairedFixtureHeldNetwork(binding, policies...)
	}
	if held() != nil {
		return refusal{"fixture-entry-hold-before-probe"}
	}
	created, err := k.create(plan)
	uid := str(created, "metadata", "uid")
	if err != nil || !distinctPairedResourceUIDs(binding.NamespaceUID, binding.Policy.UID, policyUID, uid) {
		return refusal{"fixture-entry-probe-create"}
	}
	name := str(plan, "metadata", "name")
	if _, err := k.call(ns, nil, "wait", "--for=condition=Ready", "pod/"+name, "--timeout=2m"); err != nil {
		return refusal{"fixture-entry-probe-ready"}
	}
	probe, err := k.boundFixtureEntryProbe(run, uid, plan)
	if err != nil {
		return err
	}
	for index, target := range targets {
		if held() != nil {
			return refusal{"fixture-entry-hold-before-probe"}
		}
		agent, node, err := k.fixtureEntryObserver(target.node)
		if err != nil {
			return err
		}
		if err := k.observePairedFixtureEntryDenial(ns, probe, target, pairedEntryListeners[index].port, agent.name, node, time.Now); err != nil {
			return err
		}
		current, currentNode, err := k.fixtureEntryObserver(target.node)
		if err != nil || current != agent || currentNode != node {
			return refusal{"fixture-entry-observer-changed"}
		}
	}
	currentProbe, err := k.boundFixtureEntryProbe(run, uid, plan)
	if err != nil || currentProbe != probe || held() != nil {
		return refusal{"fixture-entry-hold-after-probe"}
	}
	if err := k.retireHeldFixtureEntryProbe(binding, currentProbe); err != nil {
		return err
	}
	currentTargets, err := k.fixtureEntryTargets(input)
	return fixtureEntryAfterCleanup(targets, currentTargets, err, held)
}

func fixtureEntryAfterCleanup(targets, currentTargets [3]pairedEntryProbePod, err error, held func() error) error {
	phase := refusal{"fixture-entry-hold-after-cleanup"}
	if err != nil {
		return phase.because(err)
	}
	if currentTargets != targets {
		return phase.because(refusal{"targets-changed"})
	}
	if err := held(); err != nil {
		return phase.because(err)
	}
	return nil
}

func (k client) retireHeldFixtureEntryProbe(binding pairedRestoreBinding, probe pairedEntryProbePod) error {
	if !digits.MatchString(binding.Run) || !distinctPairedResourceUIDs(binding.NamespaceUID, probe.uid) ||
		probe.name != pairedEntryProbeName && probe.name != pairedPostReplayProbeName {
		return refusal{"fixture-entry-probe-cleanup-binding"}
	}
	namespace := pairedRestoreNamespace + binding.Run
	if err := k.deleteRestoreObject("/api/v1/namespaces/"+namespace+"/pods/"+probe.name, probe.uid); err != nil {
		return refusal{"fixture-entry-probe-delete"}
	}
	if _, err := k.call(namespace, nil, "wait", "--for=delete", "pod/"+probe.name, "--timeout=45s"); err != nil {
		return refusal{"fixture-entry-probe-delete-timeout"}
	}
	current, err := k.get(namespace, "pods", probe.name)
	if err != nil || current != nil {
		return refusal{"fixture-entry-probe-not-removed"}
	}
	return nil
}

func (k client) fixtureEntryTargets(input pairedFixtureHeldEntryInput) ([3]pairedEntryProbePod, error) {
	binding := input.Import.Binding
	run, ns := binding.Run, pairedRestoreNamespace+binding.Run
	gateway := input.Gateway
	var endpoints [3]pairedEntryProbePod
	service, err := k.get(ns, "services", pairedFixturePortalAppName)
	if err != nil || !matchesFixtureGatewayService(service, binding) || gateway.Service != pairedServiceRef(service) {
		return endpoints, refuseObject("fixture-entry-target-services", err)
	}
	if err := k.checkFixturePortalBroker(input.Broker); err != nil {
		return endpoints, err
	}
	if err := k.checkFixtureIdentity(input.Identity); err != nil {
		return endpoints, err
	}
	deployment, err := k.get(ns, "deployments.apps", pairedGatewayWorkload.deployment)
	if err != nil || gateway.Deployment.Generation != 1 || !fixtureDeploymentAvailable(deployment, gateway.Deployment) ||
		!pairedFixtureDeploymentMatches(deployment, pairedFixtureGatewayDeployment(run, ns), binding, gateway.Deployment) {
		return endpoints, refuseObject("fixture-entry-gateway", err)
	}
	spec, _ := value(deployment, "spec", "template", "spec").(object)
	gatewayUID, err := k.verifyHeldFixturePod(binding, pairedGatewayWorkload, gateway.Deployment, spec)
	if err != nil {
		return endpoints, err
	}
	if gatewayUID != gateway.PodUID {
		return endpoints, refusal{"fixture-entry-gateway-pod"}
	}
	uids := []string{gateway.PodUID, input.Broker.PodUID, input.Identity.PodUID}
	if !distinctPairedResourceUIDs(uids...) {
		return endpoints, refusal{"fixture-entry-target-uids"}
	}
	for index, listener := range pairedEntryListeners {
		pods, err := k.fixtureWorkloadPods(run, ns, listener.workload.component)
		if err != nil || len(pods) != 1 {
			return endpoints, refuseObject("fixture-entry-target-pod", err)
		}
		endpoints[index] = addressedPairedEntryPod(pods[0], ns, run, uids[index])
		if endpoints[index].name == "" {
			return endpoints, refusal{"fixture-entry-target-address"}
		}
	}
	return endpoints, nil
}

func addressedPairedEntryPod(pod object, namespace, run, uid string) pairedEntryProbePod {
	name, address, node := str(pod, "metadata", "name"), str(pod, "status", "podIP"), str(pod, "spec", "nodeName")
	if !matchesPairedResource(pod, "v1", "Pod", run, namespace, name) || str(pod, "metadata", "uid") != uid ||
		name == "" || node == "" || !uuid.MatchString(uid) || !net.ParseIP(address).IsGlobalUnicast() ||
		str(pod, "status", "phase") != "Running" || !ready(pod, "Ready") {
		return pairedEntryProbePod{}
	}
	return pairedEntryProbePod{name: name, uid: uid, address: address, node: node}
}

func (k client) boundFixtureEntryProbe(run, uid string, plan object) (pairedEntryProbePod, error) {
	namespace := pairedRestoreNamespace + run
	name := str(plan, "metadata", "name")
	raw, err := json.Marshal(plan["spec"])
	if err != nil {
		return pairedEntryProbePod{}, refusal{"fixture-entry-probe-plan"}
	}
	var expected object
	// Match the numeric types returned by the Kubernetes JSON API.
	if json.Unmarshal(raw, &expected) != nil {
		return pairedEntryProbePod{}, refusal{"fixture-entry-probe-plan"}
	}
	live, err := k.get(namespace, "pods", name)
	endpoint := addressedPairedEntryPod(live, namespace, run, uid)
	spec, _ := live["spec"].(object)
	if err != nil || endpoint.name != name || str(live, "metadata", "labels", "app.kubernetes.io/component") != pairedEntryProbeName ||
		spec["restartPolicy"] != "Never" || spec["activeDeadlineSeconds"] != expected["activeDeadlineSeconds"] ||
		!matchesHeldFixturePod(spec, expected) || !fixtureContainersReady(live, expected, "probe") {
		return pairedEntryProbePod{}, refusal{"fixture-entry-probe-binding"}
	}
	return endpoint, nil
}

func (k client) fixtureEntryObserver(node string) (pairedEntryProbePod, string, error) {
	daemon, err := k.get("kube-system", "daemonsets.apps", "cilium")
	if err != nil || str(daemon, "metadata", "name") != "cilium" || str(daemon, "metadata", "namespace") != "kube-system" ||
		value(daemon, "metadata", "deletionTimestamp") != nil || !uuid.MatchString(str(daemon, "metadata", "uid")) {
		return pairedEntryProbePod{}, "", refusal{"fixture-entry-observer-daemon"}
	}
	raw, err := k.call("kube-system", nil, "get", "pods", "-l", "k8s-app=cilium", "--field-selector=spec.nodeName="+node, "-o", "json")
	var pods struct{ Items []object }
	if err != nil || json.Unmarshal(raw, &pods) != nil || len(pods.Items) != 1 {
		return pairedEntryProbePod{}, "", refusal{"fixture-entry-observer-pod"}
	}
	pod := pods.Items[0]
	owner := fixtureController(pod, "DaemonSet")
	name, uid := str(pod, "metadata", "name"), str(pod, "metadata", "uid")
	if str(owner, "uid") != str(daemon, "metadata", "uid") || str(owner, "name") != "cilium" ||
		str(pod, "metadata", "namespace") != "kube-system" || str(pod, "spec", "nodeName") != node ||
		value(pod, "metadata", "deletionTimestamp") != nil || str(pod, "status", "phase") != "Running" ||
		!ready(pod, "Ready") || name == "" || !uuid.MatchString(uid) {
		return pairedEntryProbePod{}, "", refusal{"fixture-entry-observer-binding"}
	}
	config, err := k.get("kube-system", "configmaps", "cilium-config")
	cluster := str(config, "data", "cluster-name")
	if err != nil || cluster == "" {
		return pairedEntryProbePod{}, "", refusal{"fixture-entry-observer-cluster"}
	}
	flowNode := node
	if cluster != "default" {
		flowNode = cluster + "/" + node
	}
	return pairedEntryProbePod{name: name, uid: uid, node: node}, flowNode, nil
}

func (k client) observePairedFixtureEntryDenial(namespace string, probe, target pairedEntryProbePod, port uint16,
	agent, flowNode string, now func() time.Time,
) error {
	if probe.address == target.address {
		return refusal{"fixture-entry-probe-address"}
	}
	portNumber := strconv.Itoa(int(port))
	address := "https://" + net.JoinHostPort(target.address, portNumber) + "/healthz"
	since := now().UTC()
	result, err := k.call(namespace, nil, "exec", probe.name, "--container=probe", "--",
		"/bin/sh", "-ec", pairedEntryCurl, "fixture-entry-probe", address)
	until := now().UTC()
	if err != nil || !until.After(since) || until.Sub(since) > 15*time.Second ||
		!bytes.Equal(result, []byte("FIXTURE_ENTRY_CURL=28\n")) {
		return refusal{"fixture-entry-probe-result"}
	}
	// Hubble stamps the event on the receiving node. Each run has a new probe
	// and attempts each target once, so the offset covers only that attempt.
	since = since.Add(-pairedEntryClockTolerance)
	until = until.Add(pairedEntryClockTolerance)
	filter, err := json.Marshal(map[string][]string{
		"source_ip": {probe.address}, "source_pod": {namespace + "/" + probe.name},
		"destination_ip": {target.address}, "destination_port": {portNumber}, "protocol": {"tcp"},
		"verdict": {"DROPPED"}, "drop_reason_desc": {"POLICY_DENIED"},
	})
	if err != nil {
		return refusal{"fixture-entry-flow-filter"}
	}
	raw, err := k.call("kube-system", nil, "exec", agent, "--container=cilium-agent", "--",
		"hubble", "observe", "--server", "unix:///var/run/cilium/hubble.sock", "--timeout", "5s",
		"--since", since.Format(time.RFC3339Nano), "--until", until.Format(time.RFC3339Nano),
		"--allowlist", string(filter), "--output", "jsonpb")
	defer clear(raw)
	expected := hubblepolicy.Denial{
		Source: hubblepolicy.Endpoint{Namespace: namespace, Pod: probe.name}, SourceIP: probe.address,
		Destination: hubblepolicy.Endpoint{Namespace: namespace, Pod: target.name}, DestinationIP: target.address,
		Node: flowNode, Port: port, Since: since, Until: until, RequireIngress: true,
	}
	if err != nil || hubblepolicy.VerifyTCPDenial(bytes.NewReader(raw), expected) != nil {
		return refusal{"fixture-entry-flow-unverified"}
	}
	return nil
}

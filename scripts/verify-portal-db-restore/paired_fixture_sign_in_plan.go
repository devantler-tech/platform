package main

// cspell:words automount serviceaccount

import (
	"maps"
	"os"
)

const pairedFixtureSignInProbe = "fixture-sign-in-probe"

type pairedFixtureSignInPlan struct {
	Receipt        string   `json:"receipt"`
	ServiceAccount object   `json:"serviceAccount"`
	Policies       []object `json:"policies"`
}

func (k client) planRestoredFixtureSignIn(run string, input pairedFixturePostReplayEntryInput, archives *os.Root) (pairedFixtureSignInPlan, error) {
	if err := k.verifyPairedFixturePostReplayHold(run, input, archives); err != nil {
		return pairedFixtureSignInPlan{}, err
	}
	return restoredFixtureSignInPlan(run, input.Removal.Receipt), nil
}

func restoredFixtureSignInPlan(run, receipt string) pairedFixtureSignInPlan {
	namespace := pairedRestoreNamespace + run
	probe := object{
		ownerKey: run, "app.kubernetes.io/component": pairedFixtureSignInProbe,
		"io.cilium.k8s.policy.serviceaccount": pairedFixtureSignInProbe,
	}
	const namespaceLabel = "k8s:io.kubernetes.pod.namespace"
	probePeer := maps.Clone(probe)
	probePeer[namespaceLabel] = namespace
	policies := make([]object, 1, len(pairedEntryListeners)+1)
	egress := make([]any, 0, len(pairedEntryListeners))
	for _, listener := range pairedEntryListeners {
		destination := object{ownerKey: run, "app.kubernetes.io/component": listener.workload.component}
		destinationPeer := maps.Clone(destination)
		destinationPeer[namespaceLabel] = namespace
		port := int(listener.port)
		egress = append(egress, object{
			"toEndpoints": []any{object{"matchLabels": destinationPeer}}, "toPorts": pairedTCPPorts(port),
		})
		policies = append(policies, pairedScopedIngress("fixture-sign-in-"+listener.workload.phase, namespace, run, probePeer, destination, port))
	}
	policies[0] = pairedNetworkPolicy("fixture-sign-in-egress", namespace, run, probe, "egress", egress)
	return pairedFixtureSignInPlan{
		Receipt: receipt,
		ServiceAccount: object{
			"apiVersion": "v1", "kind": "ServiceAccount", "metadata": metadata(pairedFixtureSignInProbe, namespace, run),
			"automountServiceAccountToken": false,
		},
		Policies: policies,
	}
}

package main

import (
	"context"
	_ "embed"
	"io"
	"reflect"
	"strconv"
	"time"

	"github.com/devantler-tech/platform/internal/longhorninventory"
)

const (
	historicalRootArchiveCapacity = "5Gi"
	historicalRootArchiveBytes    = 5 << 30
	historicalRootArchiveScript   = "historical-root-receiver"
	historicalRootArchivePod      = "historical-root-writer"
)

//go:embed historical_root_archive_receiver.sh
var historicalRootArchiveReceiver string

type historicalRootDestination struct {
	Assets                    releasedV1ArchiveAssets
	Intent, Namespace, Script benchmarkResource
	Pod, Claim                benchmarkResource
	PV, V2, Policy            benchmarkResource
	Disks                     []cnpgRecoveryDiskBinding
}

func historicalRootReceiverConfig(a releasedV1ArchiveAssets) object {
	return object{
		"apiVersion": "v1", "kind": "ConfigMap", "metadata": a.metadata(historicalRootArchiveScript),
		"immutable": true, "data": object{"archive.sh": historicalRootArchiveReceiver},
	}
}

func historicalRootReceiverPod(a releasedV1ArchiveAssets) object {
	return historicalRootMountPod(a, historicalRootArchivePod, false)
}

func historicalRootMountPod(a releasedV1ArchiveAssets, name string, readOnly bool) object {
	command := `set -euo pipefail
test -r /receiver/archive.sh
test -r /archive
`
	if !readOnly {
		command += `
test -w /archive
`
	}
	pod := a.pod(name, []any{
		archiveVolume("destination", releasedV1ArchiveDestination, readOnly),
		object{"name": "receiver", "configMap": object{"name": historicalRootArchiveScript, "defaultMode": float64(292)}},
	}, []any{
		archiveMount("destination", "/archive", readOnly),
		archiveMount("receiver", "/receiver", true),
	}, command+"sleep infinity\n")
	security := valueObject(pod, "spec", "securityContext")
	security["fsGroup"], security["fsGroupChangePolicy"] = float64(26), "OnRootMismatch"
	return pod
}

func (d historicalRootDestination) observe(ctx context.Context, c client, proof historicalRootArchiveProof) (recoveryCiliumDatapath, error) {
	return d.observeMount(ctx, c, proof, d.Assets.node, historicalRootReceiverPod(d.Assets), d.Pod)
}

func (d historicalRootDestination) observeMount(ctx context.Context, c client, proof historicalRootArchiveProof,
	node string, desired object, podID benchmarkResource,
) (recoveryCiliumDatapath, error) {
	var zero recoveryCiliumDatapath
	a := d.Assets
	if c.context != "admin@prod" || a.capacity != historicalRootArchiveCapacity ||
		!validBenchmarkOwner(a.run, a.source) || a.node != historicalRootArchiveWorker || !proof.valid() {
		return zero, errHistoricalRootStage
	}
	intent, err := c.get(ctx, "configmap", historicalRootArchiveSystem, historicalRootArchiveIntentName, false)
	if err != nil || benchmarkIdentity(intent) != d.Intent || !matchHistoricalRootArchiveIntent(intent, historicalRootArchiveIntent(a, proof)) {
		return zero, errHistoricalRootStage
	}
	if err := c.verifyReleasedArchiveNamespace(ctx, a, d.Namespace); err != nil {
		return zero, errHistoricalRootStage
	}
	namespace := a.scope()
	script, err := c.get(ctx, "configmap", namespace, historicalRootArchiveScript, false)
	if err != nil || !recoveredNativeObject(script, "v1", "ConfigMap", namespace) ||
		benchmarkIdentity(script) != d.Script || value(script, "immutable") != true ||
		value(script, "binaryData") != nil ||
		text(script, "metadata", "annotations", releasedV1ArchiveOwner) != a.owner() ||
		!reflect.DeepEqual(value(script, "data"), value(historicalRootReceiverConfig(a), "data")) {
		return zero, errHistoricalRootStage
	}
	pod, err := c.readReleasedV1ArchivePod(ctx, desired, podID, node)
	if err != nil || !ready(valueObject(pod, "status")) || text(pod, "status", "phase") != "Running" {
		return zero, errHistoricalRootStage
	}
	if err := c.verifyReleasedArchivePods(ctx, a, podID); err != nil {
		return zero, errHistoricalRootStage
	}
	claim, err := c.get(ctx, "persistentvolumeclaim", namespace, releasedV1ArchiveDestination, false)
	if err != nil || benchmarkIdentity(claim) != d.Claim || !matchesReleasedV1ArchiveDestination(claim, a.destination()) {
		return zero, errHistoricalRootStage
	}
	pv, v2, err := readQualifiedV2Attachment(ctx, c, claim, node, namespace, historicalRootArchiveCapacity,
		strconv.FormatInt(historicalRootArchiveBytes, 10), d.Disks, errHistoricalRootStage)
	if err != nil || pv != d.PV || v2 != d.V2 {
		return zero, errHistoricalRootStage
	}

	isolation := a.isolation()
	expected := isolation.denyPolicy(a.run, a.source, releasedV1ArchiveOwner)
	policy, err := c.get(ctx, "ciliumnetworkpolicies.cilium.io", namespace, text(expected, "metadata", "name"), false)
	if err != nil || !recoveredNativeObject(policy, "cilium.io/v2", "CiliumNetworkPolicy", namespace) ||
		benchmarkIdentity(policy) != d.Policy ||
		text(policy, "metadata", "annotations", releasedV1ArchiveOwner) != a.owner() ||
		!reflect.DeepEqual(value(policy, "spec"), value(expected, "spec")) {
		return zero, errHistoricalRootStage
	}
	return isolation.observe(ctx, c, pod, policy, a.run, node)
}

func (d historicalRootDestination) stage(ctx context.Context, c client, proof historicalRootArchiveProof,
	bind func(context.Context) (historicalRootTargets, error), files longhorninventory.Files,
) error {
	if !commandContextActive(ctx) || !proof.valid() {
		return errHistoricalRootStage
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	before, err := d.observe(ctx, c, proof)
	if err != nil {
		return errHistoricalRootStage
	}
	return streamHistoricalRootStage(ctx, proof.Binding, proof.Digest, bind,
		func(ctx context.Context, target historicalRootTarget, w io.Writer) (string, error) {
			native := longhorninventory.Native{API: files, Target: target.Address}
			return native.StageHistoricalRoot(ctx, target.File, w)
		},
		func(ctx context.Context, input io.Reader) ([]byte, error) {
			a := d.Assets
			pod, err := c.readReleasedV1ArchivePod(ctx, historicalRootReceiverPod(a), d.Pod, a.node)
			if err != nil || !ready(valueObject(pod, "status")) || text(pod, "status", "phase") != "Running" {
				return nil, errHistoricalRootStage
			}
			output, err := executeReader(ctx, input, "kubectl", historicalRootStageArgs(a.scope(), proof.Binding, proof.Digest)...)
			if err != nil {
				return nil, errHistoricalRootStage
			}
			after, err := d.observe(ctx, c, proof)
			if err != nil || !sameStorageCopyIsolation(before, after) {
				return nil, errHistoricalRootStage
			}
			return output, nil
		})
}

func historicalRootStageArgs(namespace, binding, digest string) []string {
	const stage = `set -o pipefail; gzip -dc | /bin/bash /receiver/archive.sh stage "$1" "$2"`
	return []string{"--context=admin@prod", "--request-timeout=9m", "exec", "--stdin",
		"--namespace=" + namespace, historicalRootArchivePod, "--container=archive", "--pod-running-timeout=20s",
		"--", "/bin/bash", "-ec", stage, "historical-root", binding, digest}
}

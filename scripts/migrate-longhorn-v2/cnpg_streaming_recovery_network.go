package main

import (
	"context"
	"errors"
	"math/bits"
	"net/netip"
	"reflect"
	"slices"
	"strconv"
	"time"
)

var errCNPGStreamingCopyNetwork = errors.New("the streaming copy network is not limited to the exact PostgreSQL standby")

type cnpgStreamingCopyNetwork struct {
	cilium   recoveryCiliumAgent
	endpoint recoveryCiliumEndpoint
	standby  uint64
	revision uint64
}

// observeCNPGStreamingCopyNetwork names the check it is at in step, for the reader of a held run.
func observeCNPGStreamingCopyNetwork(ctx context.Context, c client, copyPod object, binding cnpgStreamSource, run string, step *string) (cnpgStreamingCopyNetwork, error) {
	var none cnpgStreamingCopyNetwork
	*step = "its network: the copy Pod"
	ns, name, node := binding.Cluster.Namespace, text(copyPod, "metadata", "name"), text(copyPod, "spec", "nodeName")
	if c.context != "admin@prod" || !benchmarkRunPattern.MatchString(run) ||
		!recoveredNativeObject(copyPod, "v1", "Pod", ns) || name != "lh-cnpg-stream-"+run+"-copy" ||
		text(copyPod, "metadata", "labels", cnpgStreamingRunLabel) != run ||
		text(copyPod, "metadata", "labels", cnpgStreamingPhaseLabel) != "copy" {
		return none, errCNPGStreamingCopyNetwork
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	*step = "its network: the Cilium agent"
	agent, err := storageCopyCiliumAgent(ctx, c, node)
	if err != nil {
		return none, err
	}
	native := func(args ...string) ([]byte, error) {
		prefix := []string{"exec", agent.Pod, "--namespace=kube-system", "--container=cilium-agent",
			"--pod-running-timeout=12s", "--", "cilium-dbg"}
		return c.kubectl(ctx, nil, append(prefix, args...)...)
	}
	*step = "its network: the Cilium version and settings"
	version, err := native("version", "-o", "json")
	if err != nil {
		return none, errCNPGStreamingCopyNetwork
	}
	config, err := native("config", "--all", "-o", "json")
	if err != nil {
		return none, errCNPGStreamingCopyNetwork
	}
	if _, err := readRecoveryCiliumConfiguration(config, version); err != nil {
		return none, err
	}
	scope := storageCopyIsolationScope{Namespace: ns, Label: cnpgStreamingRunLabel}
	copyEndpoint := func() (recoveryCiliumEndpoint, uint64, error) {
		var none recoveryCiliumEndpoint
		repository, err := native("policy", "get", "-o", "json")
		if err != nil {
			return none, 0, errCNPGStreamingCopyNetwork
		}
		revision, _, err := decodeRecoveryPolicyRepository(repository)
		if err != nil {
			return none, 0, err
		}
		pod, err := c.get(ctx, "pods", ns, name, false)
		if err != nil || benchmarkIdentity(pod) != benchmarkIdentity(copyPod) || !reflect.DeepEqual(value(pod, "spec"), value(copyPod, "spec")) {
			return none, 0, errCNPGStreamingCopyNetwork
		}
		addr, err := recoveryAddress(text(pod, "status", "podIP"))
		if err != nil {
			return none, 0, err
		}
		if !netip.MustParseAddr(addr).Is4() {
			return none, 0, errCNPGStreamingCopyNetwork
		}
		raw, err := native("endpoint", "get", "ipv4:"+addr, "-o", "json")
		if err != nil {
			return none, 0, errCNPGStreamingCopyNetwork
		}
		cep, err := c.get(ctx, "ciliumendpoints.cilium.io", ns, name, false)
		if err != nil {
			return none, 0, err
		}
		endpoint, err := bindCiliumEndpoint(raw, cep, pod, revision, ns, "Running")
		if err != nil || !scope.copyIdentity(raw, cep, run) {
			return none, 0, errCNPGStreamingCopyNetwork
		}
		return endpoint, revision, nil
	}
	*step = "its network: the standby's identity"
	standby, err := readCNPGStreamingStandbyIdentity(ctx, c, binding)
	if err != nil {
		return none, err
	}
	*step = "its network: the copy Pod's endpoint"
	endpoint, revision, err := copyEndpoint()
	if err != nil {
		return none, err
	}
	*step = "its network: what the copy Pod may reach"
	raw, err := native("bpf", "policy", "get", strconv.FormatUint(endpoint.EndpointID, 10), "-o", "json")
	if err != nil || verifyCNPGStreamingCopyMap(raw, standby) != nil {
		return none, errCNPGStreamingCopyNetwork
	}
	*step = "its network: a change during the check"
	after, currentRevision, err := copyEndpoint()
	if err != nil || after != endpoint || currentRevision != revision {
		return none, errCNPGStreamingCopyNetwork
	}
	currentStandby, err := readCNPGStreamingStandbyIdentity(ctx, c, binding)
	if err != nil || currentStandby != standby {
		return none, errCNPGStreamingCopyNetwork
	}
	currentAgent, err := storageCopyCiliumAgent(ctx, c, node)
	if err != nil || currentAgent != agent {
		return none, errCNPGStreamingCopyNetwork
	}
	return cnpgStreamingCopyNetwork{cilium: agent, endpoint: endpoint, standby: standby, revision: revision}, nil
}

func readCNPGStreamingStandbyIdentity(ctx context.Context, c client, binding cnpgStreamSource) (uint64, error) {
	ns, name := binding.Member.Namespace, binding.Member.Name
	pod, err := c.get(ctx, "pod", ns, name, false)
	if err != nil || benchmarkIdentity(pod) != binding.Member || text(pod, "status", "podIP") != binding.Endpoint ||
		text(pod, "metadata", "labels", "cnpg.io/instanceRole") != "replica" {
		return 0, errCNPGStreamingCopyNetwork
	}
	process, err := postgresExecutable(pod)
	if err != nil || process != binding.Process {
		return 0, errCNPGStreamingCopyNetwork
	}
	cep, err := c.get(ctx, "ciliumendpoints.cilium.io", ns, name, false)
	if err != nil || verifyCiliumPodCEPOwnership(cep, pod) != nil {
		return 0, errCNPGStreamingCopyNetwork
	}
	addresses, err := ciliumPodAddresses(cep, pod)
	labels, _ := value(cep, "status", "identity", "labels").([]any)
	ident, valid := nativeObservationUint(value(cep, "status", "identity", "id"))
	if err != nil || !addresses[binding.Endpoint] || !recoveryNamespaceIdentity(labels, ns) ||
		!slices.Contains(labels, any("k8s:cnpg.io/instanceName="+name)) ||
		!slices.Contains(labels, any("k8s:cnpg.io/cluster="+binding.Cluster.Name)) ||
		!valid || ident < 256 || ident > 1<<32-1 {
		return 0, errCNPGStreamingCopyNetwork
	}
	return ident, nil
}

// The v1.20.5 cilium-dbg JSON serializes the native eBPF map key and value.
// Both supported agent architectures are little-endian. Require a fully
// specified identity, protocol and destination port in the sole allow entry.
// A deny entry cannot supply that positive witness.
func verifyCNPGStreamingCopyMap(raw []byte, standbyIdentity uint64) error {
	const (
		egress  = 1
		tcp     = 6
		prefix  = 64 // Identity (32), direction (8), IP protocol (8), and port (16).
		denyBit = 1
	)
	if standbyIdentity < 256 || standbyIdentity > 1<<32-1 {
		return errCNPGStreamingCopyNetwork
	}
	var entries []object
	if decodeIsolationJSON(raw, &entries) != nil || len(entries) == 0 {
		return errCNPGStreamingCopyNetwork
	}
	allows := 0
	for _, entry := range entries {
		key := valueObject(entry, "Key")
		length, lengthOK := nativeObservationUint(value(key, "Prefixlen"))
		direction, directionOK := nativeObservationUint(value(key, "TrafficDirection"))
		flags, flagsOK := nativeObservationUint(value(entry, "Flags"))
		identity, idOK := nativeObservationUint(value(key, "Identity"))
		protocol, protocolOK := nativeObservationUint(value(key, "Nexthdr"))
		port, portOK := nativeObservationUint(value(key, "DestPortNetwork"))
		proxy, proxyOK := nativeObservationUint(value(entry, "ProxyPortNetwork"))
		auth, authOK := nativeObservationUint(value(entry, "AuthRequirement"))
		if !lengthOK || !directionOK || !flagsOK || !idOK || !protocolOK || !portOK || !proxyOK || !authOK ||
			length < 40 || length > prefix || direction > egress || flags > 255 || (flags&6) != 0 ||
			flags>>3 != length-40 || identity > 1<<32-1 || protocol > 255 || port > 65535 {
			return errCNPGStreamingCopyNetwork
		}
		if flags&denyBit != 0 {
			continue
		}
		if length != prefix || direction != egress || identity != standbyIdentity || protocol != tcp ||
			port != uint64(bits.ReverseBytes16(5432)) || proxy != 0 || auth != 0 {
			return errCNPGStreamingCopyNetwork
		}
		allows++
	}
	if allows != 1 {
		return errCNPGStreamingCopyNetwork
	}
	return nil
}

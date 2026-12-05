package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"slices"
	"time"
)

const mailOIDCEgressConfirm = "read-email-oidc-egress"

var errOIDCEgress = errors.New("inconclusive OIDC egress evidence")

type oidcEgressCounts struct {
	PolicyDenied, OtherDrop, Proxy, Network, OtherForward int
	proxyPort                                             uint16
}

// Match the exact node, workloads, resolver answers, protocol and time window.
// Only counts of named outcomes leave the protected runner.
func classifyOIDCEgress(data []byte, source netip.Addr, destinations []netip.Addr, node string, since, until time.Time) (oidcEgressCounts, error) {
	var counts oidcEgressCounts
	decoder := json.NewDecoder(bytes.NewReader(data))
	for i := 0; i <= 8; i++ {
		var raw json.RawMessage
		if err := decoder.Decode(&raw); errors.Is(err, io.EOF) && i > 0 {
			return counts, nil
		} else if err != nil || i == 8 || uniqueJSON(raw) != nil {
			return oidcEgressCounts{}, errOIDCEgress
		}
		var event struct {
			Flow struct {
				Time      time.Time `json:"time"`
				Node      string    `json:"node_name"`
				Direction string    `json:"traffic_direction"`
				Verdict   string    `json:"verdict"`
				Reason    string    `json:"drop_reason_desc"`
				Point     string    `json:"trace_observation_point"`
				ProxyPort uint32    `json:"proxy_port"`
				Source    struct {
					Namespace string
					Pod       string `json:"pod_name"`
				}
				IP struct{ Source, Destination netip.Addr }
				L4 struct {
					TCP struct {
						Port  uint16 `json:"destination_port"`
						Flags struct{ SYN, ACK bool }
					}
				}
			}
		}
		if json.Unmarshal(raw, &event) != nil {
			return oidcEgressCounts{}, errOIDCEgress
		}
		flow := event.Flow
		if flow.Time.IsZero() || flow.Time.Before(since) || flow.Time.After(until) || flow.Node != node || flow.Direction != "EGRESS" ||
			flow.Source.Namespace != "private-mail" || flow.Source.Pod != "private-mail-0" || flow.IP.Source != source || !slices.Contains(destinations, flow.IP.Destination) ||
			flow.L4.TCP.Port != 443 || !flow.L4.TCP.Flags.SYN || flow.L4.TCP.Flags.ACK {
			return oidcEgressCounts{}, errOIDCEgress
		}
		switch {
		case flow.Verdict == "DROPPED" && (flow.Reason == "POLICY_DENIED" || flow.Reason == "POLICY_DENY"):
			counts.PolicyDenied++
		case flow.Verdict == "DROPPED":
			counts.OtherDrop++
		case flow.Verdict == "FORWARDED" && flow.Point == "TO_PROXY":
			if counts.Proxy == 0 && flow.ProxyPort <= 65535 {
				counts.proxyPort = uint16(flow.ProxyPort)
			}
			if uint32(counts.proxyPort) != flow.ProxyPort {
				counts.proxyPort = 0
			}
			counts.Proxy++
		case flow.Verdict == "FORWARDED" && flow.Point == "TO_NETWORK":
			counts.Network++
		case flow.Verdict == "FORWARDED":
			counts.OtherForward++
		default:
			return oidcEgressCounts{}, errOIDCEgress
		}
	}
	return oidcEgressCounts{}, errOIDCEgress
}

// Check the local addresses Envoy reports as listening, keeping the inventory
// on the runner. The listener receipt does not prove that a packet arrived.
func oidcProxyListenerStatus(raw []byte, port uint16) string {
	if port == 0 || len(raw) > maxOutput || uniqueJSON(raw) != nil {
		return "INCONCLUSIVE"
	}
	type address struct {
		SocketAddress *struct {
			Protocol  string
			Address   netip.Addr
			PortValue uint16 `json:"port_value"`
		} `json:"socket_address"`
		Pipe *struct{ Path string }
	}
	var inventory struct {
		ListenerStatuses []struct {
			Name                     string
			LocalAddress             address   `json:"local_address"`
			AdditionalLocalAddresses []address `json:"additional_local_addresses"`
		} `json:"listener_statuses"`
	}
	if json.Unmarshal(raw, &inventory) != nil || len(inventory.ListenerStatuses) == 0 {
		return "INCONCLUSIVE"
	}
	status := "MISSING"
	for _, listener := range inventory.ListenerStatuses {
		if listener.Name == "" {
			return "INCONCLUSIVE"
		}
		for _, local := range append([]address{listener.LocalAddress}, listener.AdditionalLocalAddresses...) {
			socket := local.SocketAddress
			if socket == nil && local.Pipe != nil && local.Pipe.Path != "" {
				continue
			}
			if socket == nil || local.Pipe != nil || !socket.Address.IsValid() || socket.PortValue == 0 {
				return "INCONCLUSIVE"
			}
			if socket.Protocol != "" && socket.Protocol != "TCP" && socket.Protocol != "UDP" {
				return "INCONCLUSIVE"
			}
			if socket.PortValue == port && socket.Protocol != "UDP" {
				status = "LISTENING"
			}
		}
	}
	return status
}

type oidcFlowSource struct {
	Workload binding
	Address  netip.Addr
	Daemon   string
	Agent    ingressAgent
	Cluster  ingressCluster
}

func readOIDCFlowSource(ctx context.Context, run executor) (oidcFlowSource, error) {
	var source oidcFlowSource
	raw, err := request(ctx, run, "get", "pod", "private-mail-0", "-n", "private-mail", "-o", "json")
	if err != nil {
		return source, err
	}
	defer clear(raw)
	source.Workload, err = bindMailOIDCPod(raw)
	var pod struct{ Status struct{ PodIP netip.Addr } }
	if err != nil || json.Unmarshal(raw, &pod) != nil || !pod.Status.PodIP.Is4() || !pod.Status.PodIP.IsGlobalUnicast() {
		return source, errOIDCEgress
	}
	source.Address = pod.Status.PodIP
	raw, err = request(ctx, run, "get", "configmap", "cilium-config", "-n", "kube-system", "-o", "json")
	if err != nil {
		return source, err
	}
	source.Cluster, err = bindIngressCluster(raw)
	if err != nil {
		return source, err
	}
	raw, err = request(ctx, run, "get", "daemonset", "cilium", "-n", "kube-system", "-o", "json")
	if err != nil {
		return source, err
	}
	source.Daemon, err = ingressDaemonUID(raw)
	if err != nil {
		return source, err
	}
	raw, err = request(ctx, run, "get", "pods", "-n", "kube-system", "-l", "k8s-app=cilium", "-o", "json")
	if err != nil {
		return source, err
	}
	source.Agent, err = bindIngressAgent(raw, source.Workload.Node, source.Daemon)
	return source, err
}

func oidcResolvedIPv4(raw []byte) ([]netip.Addr, error) {
	var addrs []netip.Addr
	for _, line := range bytes.Split(bytes.TrimSpace(raw), []byte("\n")) {
		fields := bytes.Fields(line)
		if len(fields) < 2 || len(fields) > 3 {
			return nil, errOIDCEgress
		}
		addr, err := netip.ParseAddr(string(fields[0]))
		if err != nil || !addr.Is4() || !addr.IsGlobalUnicast() {
			return nil, errOIDCEgress
		}
		if !slices.Contains(addrs, addr) {
			addrs = append(addrs, addr)
		}
	}
	if len(addrs) == 0 || len(addrs) > 8 {
		return nil, errOIDCEgress
	}
	return addrs, nil
}

func observeMailOIDCEgress(ctx context.Context, run executor, out io.Writer) int {
	unverified := func(stage string) int {
		_, _ = fmt.Fprintf(out, "MAIL_OIDC_EGRESS=INCONCLUSIVE stage=%s\n", stage)
		return 3
	}
	before, err := readOIDCFlowSource(ctx, run)
	if err != nil {
		return unverified("source-before")
	}
	raw, err := request(ctx, run, "exec", "-n", "private-mail", "private-mail-0", "-c", "private-mail", "--", "/usr/bin/getent", "ahostsv4", mailOIDCDexHost)
	if err != nil {
		return unverified("resolver")
	}
	addresses, err := oidcResolvedIPv4(raw)
	clear(raw)
	if err != nil {
		return unverified("resolver-receipt")
	}
	since := time.Now().UTC()
	code := observeMailOIDC(ctx, run, out)
	if code != 1 {
		return code
	}
	until := time.Now().UTC()
	filter, err := json.Marshal(map[string]any{
		"source_ip": []netip.Addr{before.Address}, "source_pod": []string{"private-mail/private-mail-0"},
		"destination_ip": addresses, "destination_port": []string{"443"}, "protocol": []string{"tcp"},
		"tcp_flags": []map[string]bool{{"SYN": true}}, "traffic_direction": []string{"EGRESS"},
		"verdict": []string{"FORWARDED", "DROPPED"},
	})
	if err != nil || !until.After(since) || until.Sub(since) > 45*time.Second {
		return unverified("flow-filter")
	}
	raw, err = request(ctx, run, "exec", "-n", "kube-system", before.Agent.Name, "-c", "cilium-agent", "--", "hubble", "observe",
		"--server", "unix:///var/run/cilium/hubble.sock", "--timeout", "5s", "--last", "8", "--since", since.Format(time.RFC3339Nano),
		"--until", until.Format(time.RFC3339Nano), "--allowlist", string(filter), "--output", "jsonpb")
	if err != nil {
		return unverified("flow-read")
	}
	defer clear(raw)
	node := before.Workload.Node
	if before.Cluster.Name != "default" {
		node = before.Cluster.Name + "/" + node
	}
	counts, err := classifyOIDCEgress(raw, before.Address, addresses, node, since, until)
	if err != nil {
		return unverified("flow-receipt")
	}
	listener := "INCONCLUSIVE"
	if counts.proxyPort != 0 {
		sockets, err := request(ctx, run, "exec", "-n", "kube-system", before.Agent.Name, "-c", "cilium-agent",
			"--", "cilium-dbg", "envoy", "admin", "listeners", "-o", "json")
		if err == nil {
			listener = oidcProxyListenerStatus(sockets, counts.proxyPort)
		}
		clear(sockets)
	}
	after, err := readOIDCFlowSource(ctx, run)
	if err != nil || after != before {
		return unverified("source-after")
	}
	if _, err := fmt.Fprintf(out, "MAIL_OIDC_EGRESS=OBSERVED policy_denied=%d other_drop=%d proxy=%d network=%d other_forward=%d\n",
		counts.PolicyDenied, counts.OtherDrop, counts.Proxy, counts.Network, counts.OtherForward); err != nil {
		return 3
	}
	if _, err := fmt.Fprintf(out, "MAIL_OIDC_PROXY_LISTENER=%s\n", listener); err != nil {
		return 3
	}
	return code
}

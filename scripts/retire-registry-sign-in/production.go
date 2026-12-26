package main

import (
	"context"
	"errors"
	"io"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/cosi-project/runtime/pkg/safe"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/siderolabs/talos/pkg/machinery/api/machine"
	talos "github.com/siderolabs/talos/pkg/machinery/client"
	talosconfig "github.com/siderolabs/talos/pkg/machinery/client/config"
	machineconfig "github.com/siderolabs/talos/pkg/machinery/config"
	"github.com/siderolabs/talos/pkg/machinery/resources/config"
	"github.com/siderolabs/talos/pkg/machinery/resources/hardware"
	"google.golang.org/grpc"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/tools/clientcmd"
)

const requestTimeout = 30 * time.Second

var nodeResource = schema.GroupVersionResource{Version: "v1", Resource: "nodes"}

var (
	errKubernetes = errors.New("the production Kubernetes API is unavailable")
	errTalos      = errors.New("the production Talos API is unavailable")
	errServer     = errors.New("the server could not be read")
)

type production struct {
	kubernetes dynamic.Interface
	talos      *talos.Client
}

func connect(ctx context.Context, kubeconfig, talosConfig string) (*production, error) {
	if kubeconfig == "" || talosConfig == "" {
		return nil, errors.New("both production credentials are required")
	}
	rest, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		&clientcmd.ClientConfigLoadingRules{ExplicitPath: kubeconfig},
		&clientcmd.ConfigOverrides{CurrentContext: "admin@prod"},
	).ClientConfig()
	if err != nil || rest.Insecure || !strings.HasPrefix(rest.Host, "https://") {
		return nil, errKubernetes
	}
	rest.Timeout = requestTimeout
	nodes, err := dynamic.NewForConfig(rest)
	if err != nil {
		return nil, errKubernetes
	}
	settings, err := talosconfig.Open(talosConfig)
	if err != nil {
		return nil, errTalos
	}
	// Without its own CA the client would trust the system's.
	selected := settings.Contexts[settings.Context]
	if selected == nil || selected.CA == "" || selected.Crt == "" || selected.Key == "" || len(selected.Endpoints) == 0 {
		return nil, errTalos
	}
	connection, err := talos.New(ctx, talos.WithConfig(settings), talos.WithGRPCDialOptions(grpc.WithNoProxy()))
	if err != nil {
		return nil, errTalos
	}
	return &production{kubernetes: nodes, talos: connection}, nil
}

func (p *production) close() { _ = p.talos.Close() }

func (p *production) servers(ctx context.Context) ([]server, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	list, err := p.kubernetes.Resource(nodeResource).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, errKubernetes
	}
	servers := make([]server, 0, len(list.Items))
	for _, item := range list.Items {
		var node corev1.Node
		if runtime.DefaultUnstructuredConverter.FromUnstructured(item.Object, &node) != nil || node.Name == "" {
			return nil, errKubernetes
		}
		servers = append(servers, fromNode(node))
	}
	slices.SortFunc(servers, func(a, b server) int { return strings.Compare(a.name, b.name) })
	return servers, nil
}

func fromNode(node corev1.Node) server {
	s := server{name: node.Name, hardware: node.Status.NodeInfo.SystemUUID, boot: node.Status.NodeInfo.BootID, closed: node.Spec.Unschedulable}
	_, s.controlPlane = node.Labels["node-role.kubernetes.io/control-plane"]
	for _, condition := range node.Status.Conditions {
		if condition.Type == corev1.NodeReady {
			s.ready = condition.Status == corev1.ConditionTrue
		}
	}
	for _, address := range node.Status.Addresses {
		if address.Type != corev1.NodeInternalIP {
			continue
		}
		if ip, err := netip.ParseAddr(address.Address); err == nil && ip.Is4() && ip.IsPrivate() {
			s.address = ip.String()
		}
	}
	return s
}

// config proves the hardware first, so that no other machine can answer.
func (p *production) config(ctx context.Context, s server, id string) (machineconfig.Provider, error) {
	if s.address == "" || s.hardware == "" {
		return nil, errServer
	}
	ctx, cancel := context.WithTimeout(talos.WithNode(ctx, s.address), requestTimeout)
	defer cancel()
	return readConfig(ctx, p.talos.COSI, s.hardware, id)
}

func readConfig(ctx context.Context, resources state.State, identity, id string) (machineconfig.Provider, error) {
	if err := proveHardware(ctx, resources, identity); err != nil {
		return nil, err
	}
	found, err := safe.StateGetByID[*config.MachineConfig](ctx, resources, id)
	if err != nil {
		return nil, err
	}
	return found.Provider(), nil
}

// proveHardware hides a missing resource, which a caller could otherwise take for
// a missing saved copy. It keeps the status of a server that does not answer.
func proveHardware(ctx context.Context, resources state.State, identity string) error {
	host, err := safe.StateGetByID[*hardware.SystemInformation](ctx, resources, hardware.SystemInformationID)
	if err != nil && !state.IsNotFoundError(err) {
		return err
	}
	if err != nil || !strings.EqualFold(host.TypedSpec().UUID, identity) {
		return errServer
	}
	return nil
}

func (p *production) read(ctx context.Context, s server) (settings, error) {
	if s.address == "" || s.hardware == "" {
		return settings{}, errServer
	}
	ctx, cancel := context.WithTimeout(talos.WithNode(ctx, s.address), requestTimeout)
	defer cancel()
	current, err := readSettings(ctx, p.talos.COSI, s.hardware)
	if err != nil {
		return settings{}, err
	}
	// Kubernetes learns of a new start only later, so ask the server itself.
	current.boot, err = readBoot(ctx, p.talos)
	return current, err
}

func readBoot(ctx context.Context, client *talos.Client) (string, error) {
	reader, err := client.Read(ctx, "/proc/sys/kernel/random/boot_id")
	if err != nil {
		return "", errServer
	}
	defer reader.Close() //nolint:errcheck // Nothing is written.
	raw, err := io.ReadAll(io.LimitReader(reader, 64))
	if boot := strings.TrimSpace(string(raw)); err == nil && len(boot) == 36 {
		return boot, nil
	}
	return "", errServer
}

func readSettings(ctx context.Context, resources state.State, identity string) (settings, error) {
	if proveHardware(ctx, resources, identity) != nil {
		return settings{}, errServer
	}
	running, err := safe.StateGetByID[*config.MachineConfig](ctx, resources, config.ActiveID)
	if err != nil {
		return settings{}, errServer
	}
	raw, err := running.Provider().Bytes()
	if err != nil {
		return settings{}, errServer
	}
	// Talos lists the saved copy only after a change since the last start.
	// Without one, the server still runs exactly what it saved. A short trial
	// change (talosctl --mode=try) is the one exception, and nothing here uses it.
	saved, err := safe.StateGetByID[*config.MachineConfig](ctx, resources, config.PersistentID)
	if state.IsNotFoundError(err) {
		return settings{running: raw, saved: raw}, nil
	}
	if err != nil {
		return settings{}, errServer
	}
	copied, err := saved.Provider().Bytes()
	if err != nil {
		return settings{}, errServer
	}
	return settings{running: raw, saved: copied}, nil
}

func (p *production) apply(ctx context.Context, s server, raw []byte, dryRun bool) error {
	ctx, cancel := context.WithTimeout(talos.WithNode(ctx, s.address), requestTimeout)
	defer cancel()
	response, err := p.talos.ApplyConfiguration(ctx, &machine.ApplyConfigurationRequest{
		Data:   raw,
		Mode:   machine.ApplyConfigurationRequest_NO_REBOOT,
		DryRun: dryRun,
	})
	// The response's details hold a diff of the settings, so they stay unread.
	if err != nil || len(response.GetMessages()) != 1 ||
		response.GetMessages()[0].GetMode() != machine.ApplyConfigurationRequest_NO_REBOOT {
		return errServer
	}
	return nil
}

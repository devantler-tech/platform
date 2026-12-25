// Command observe-registry-logins reports which nodes have a registry login in
// their Talos configuration, without printing anything from it.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"

	"github.com/cosi-project/runtime/pkg/safe"
	"github.com/cosi-project/runtime/pkg/state"
	talos "github.com/siderolabs/talos/pkg/machinery/client"
	"github.com/siderolabs/talos/pkg/machinery/config"
	"github.com/siderolabs/talos/pkg/machinery/config/types/cri"
	configresource "github.com/siderolabs/talos/pkg/machinery/resources/config"
	grpcstatus "google.golang.org/grpc/status"
)

const registry = "ghcr.io"

type node struct{ name, address string }

// reader returns the configuration of the node with this address. The ID is that
// of the active or of the persistent one.
type reader func(ctx context.Context, address, id string) (config.Provider, error)

// finding says which logins one configuration holds. The last field also covers a
// file written for containerd, which can hold a login of its own.
type finding struct{ machine, document, mirror, other bool }

// inspect uses the presence of a login alone. No value leaves this function.
func inspect(provider config.Provider) finding {
	var found finding

	if raw := provider.RawV1Alpha1(); raw != nil && raw.MachineConfig != nil {
		registries := raw.MachineConfig.MachineRegistries //nolint:staticcheck // The deprecated block is what this looks for.
		_, found.mirror = registries.RegistryMirrors[registry]

		for host, settings := range registries.RegistryConfig {
			if settings == nil || settings.RegistryAuth == nil {
				continue
			}

			if host == registry {
				found.machine = true
			} else {
				found.other = true
			}
		}

		for _, file := range raw.MachineConfig.MachineFiles { //nolint:staticcheck // As above: an old configuration can still hold one.
			if file != nil && (strings.HasPrefix(file.FilePath, "/etc/cri/") || strings.Contains(file.FileContent, registry)) {
				found.other = true
			}
		}
	}

	for _, document := range provider.Documents() {
		login, ok := document.(*cri.RegistryAuthConfigV1Alpha1)
		if !ok {
			continue
		}

		if login.Name() == registry {
			found.document = true
		} else {
			found.other = true
		}
	}

	return found
}

// nodes reads the names and internal addresses out of a Kubernetes NodeList.
func nodes(raw []byte) ([]node, error) {
	var list struct {
		Items []struct {
			Metadata struct{ Name string }
			Status   struct {
				Addresses []struct{ Type, Address string }
			}
		}
	}
	if json.Unmarshal(raw, &list) != nil || len(list.Items) == 0 {
		return nil, errors.New("the node list is unreadable or empty")
	}

	var out []node

	for _, item := range list.Items {
		address := ""

		for _, candidate := range item.Status.Addresses {
			if candidate.Type == "InternalIP" && address == "" {
				address = candidate.Address
			}
		}

		if item.Metadata.Name == "" || address == "" {
			return nil, errors.New("a node has no name or internal address")
		}

		out = append(out, node{item.Metadata.Name, address})
	}

	slices.SortFunc(out, func(a, b node) int { return strings.Compare(a.name, b.name) })

	return out, nil
}

// report writes two lines per node and returns the exit status. A configuration
// that cannot be read is unknown and never counts as one without a login. The
// error is not printed, because a parser may quote the configuration in it; only
// the name of its gRPC status is.
//
// Every line is padded to one width: the encrypted output is public, and its
// length would otherwise tell how many logins were found.
func report(ctx context.Context, all []node, read reader, out io.Writer) int {
	status := 0
	line := func(name, label, result string) {
		_, _ = fmt.Fprintf(out, "%s %-10s %-52s\n", name, label, result)
	}

	for _, target := range all {
		var active config.Provider

		for _, id := range []string{configresource.ActiveID, configresource.PersistentID} {
			label := "active"
			if id == configresource.PersistentID {
				label = "persistent"
			}

			provider, err := read(ctx, target.address, id)
			if id == configresource.ActiveID {
				active = provider
			} else if state.IsNotFoundError(err) {
				// Talos lists the saved copy only after a change since the node
				// started. Without one, it still runs exactly what it saved. A
				// short trial change (talosctl --mode=try) is the one exception.
				provider, err = active, nil
			}

			if err != nil || provider == nil {
				status = 3

				line(target.name, label, "unknown "+grpcstatus.Code(err).String())

				continue
			}

			found := inspect(provider)
			line(target.name, label, fmt.Sprintf("machine=%s document=%s mirror=%s other=%s",
				yesNo(found.machine), yesNo(found.document), yesNo(found.mirror), yesNo(found.other)))
		}
	}

	return status
}

func yesNo(value bool) string {
	if value {
		return "yes"
	}

	return "no"
}

func run(ctx context.Context, out io.Writer) (status int) {
	unknown := func(reason string) int {
		_, _ = fmt.Fprintln(out, "REGISTRY_LOGINS=UNKNOWN", reason)

		return 3
	}

	// What a panic prints can hold a part of the configuration.
	defer func() {
		if recover() != nil {
			status = unknown("the program failed")
		}
	}()

	path := os.Getenv("TALOSCONFIG")
	if os.Getenv("PROD_OPERATION") != "observe-registry-logins" || path == "" {
		return unknown("run it through its workflow")
	}

	raw, err := exec.CommandContext(ctx, "kubectl", "--context=admin@prod", "--request-timeout=20s",
		"get", "nodes", "--output=json").Output()
	if err != nil {
		return unknown("the nodes cannot be listed")
	}

	all, err := nodes(raw)
	if err != nil {
		return unknown(err.Error())
	}

	client, err := talos.New(ctx, talos.WithConfigFromFile(path))
	if err != nil {
		return unknown("the Talos client cannot be opened")
	}
	defer client.Close() //nolint:errcheck // Nothing is written.

	return report(ctx, all, func(ctx context.Context, address, id string) (config.Provider, error) {
		ctx, cancel := context.WithTimeout(talos.WithNode(ctx, address), 30*time.Second)
		defer cancel()

		found, err := safe.ReaderGetByID[*configresource.MachineConfig](ctx, client.COSI, id)
		if err != nil {
			return nil, err
		}

		return found.Provider(), nil
	}, out)
}

func main() {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	status := run(ctx, os.Stdout)

	cancel()
	os.Exit(status)
}

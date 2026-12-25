package main

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/cosi-project/runtime/pkg/state"
	"github.com/siderolabs/talos/pkg/machinery/config"
	"github.com/siderolabs/talos/pkg/machinery/config/types/cri"
	configresource "github.com/siderolabs/talos/pkg/machinery/resources/config"
	grpcstatus "google.golang.org/grpc/status"
)

const checkOperation = "check-registry-sign-in"

// errUnknown is a check that did not read every server. It never counts as one
// that found no sign-in.
var errUnknown = errors.New("not every server could be read")

// finding says which sign-ins one configuration holds. machine is the old block
// machine.registries.config, document a separate RegistryAuthConfig, and mirror
// a mirror for the registry. other is a sign-in for another registry, or a file
// that is written for containerd or names the registry.
type finding struct{ machine, document, mirror, other bool }

// inspect uses the presence of a sign-in alone. No value leaves this function.
func inspect(provider config.Provider) finding {
	var found finding
	if raw := provider.RawV1Alpha1(); raw != nil && raw.MachineConfig != nil {
		registries := raw.MachineConfig.MachineRegistries //nolint:staticcheck // The deprecated block is what this looks for.
		_, found.mirror = registries.RegistryMirrors[registryHost]
		for host, settings := range registries.RegistryConfig {
			switch {
			case settings == nil || settings.RegistryAuth == nil:
			case host == registryHost:
				found.machine = true
			default:
				found.other = true
			}
		}
		for _, file := range raw.MachineConfig.MachineFiles { //nolint:staticcheck // As above: an old configuration can still hold one.
			if file != nil && (strings.HasPrefix(file.FilePath, "/etc/cri/") || strings.Contains(file.FileContent, registryHost)) {
				found.other = true
			}
		}
	}
	for _, document := range provider.Documents() {
		if signIn, ok := document.(*cri.RegistryAuthConfigV1Alpha1); ok {
			if signIn.Name() == registryHost {
				found.document = true
			} else {
				found.other = true
			}
		}
	}
	return found
}

// check prints two lines for each server: the configuration it runs and the one
// it saved. It changes nothing.
//
// An error is never printed, because a parser may quote the configuration in it;
// only the name of its gRPC status is. Every line has the same width: the length
// of the encrypted output is public, and would otherwise tell what was found.
func (o operation) check(ctx context.Context) error {
	servers, err := o.cluster.servers(ctx)
	if err != nil || len(servers) == 0 {
		return errUnknown
	}
	complete := true
	for _, s := range servers {
		active, activeErr := o.cluster.config(ctx, s, configresource.ActiveID)
		saved, savedErr := o.cluster.config(ctx, s, configresource.PersistentID)
		// Talos lists the saved copy only after a change since the last start.
		// Without one, the server still runs exactly what it saved. A short trial
		// change (talosctl --mode=try) is the one exception.
		if state.IsNotFoundError(savedErr) {
			saved, savedErr = active, activeErr
		}
		for _, copied := range []struct {
			label    string
			provider config.Provider
			err      error
		}{{"active", active, activeErr}, {"persistent", saved, savedErr}} {
			result := "unknown " + grpcstatus.Code(copied.err).String()
			if readable(copied.provider) && copied.err == nil {
				found := inspect(copied.provider)
				result = fmt.Sprintf("machine=%s document=%s mirror=%s other=%s",
					yesNo(found.machine), yesNo(found.document), yesNo(found.mirror), yesNo(found.other))
			} else {
				complete = false
			}
			_, _ = fmt.Fprintf(o.out, "%s %-10s %-52s\n", s.name, copied.label, result)
		}
	}
	if !complete {
		return errUnknown
	}
	return nil
}

// readable refuses settings without the section that can hold the old block.
func readable(provider config.Provider) bool {
	if provider == nil {
		return false
	}
	v1 := provider.RawV1Alpha1()
	return v1 != nil && v1.MachineConfig != nil
}

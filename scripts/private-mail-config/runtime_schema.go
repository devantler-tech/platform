package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os/exec"
	"slices"
	"time"
)

type runtimeSchema struct {
	version, cli, domainEnabled, implicitTLS, applicationEnabled, applicationInterval, aliasEnabled, relayHostField string
	v1                                                                                                              bool
	// relayAuthObject says that the relay's sign-in is one tagged property, not two.
	relayAuthObject bool
}

// schemaFor selects an audited schema. Omission preserves the deployed baseline.
func schemaFor(version string) (runtimeSchema, error) {
	switch version {
	case "", "0.16.27":
		return runtimeSchema{"0.16.27", "1.0.14", "isEnabled", "tlsImplicit", "enabled", "autoUpdateFrequency", "enabled", "address", false, false}, nil
	case "1.2.1":
		return runtimeSchema{version, "2.0.1", "enable", "implicitTls", "enable", "autoUpdateInterval", "enable", "host", true, false}, nil
	case "1.3.2":
		return runtimeSchema{version, "2.0.2", "enable", "implicitTls", "enable", "autoUpdateInterval", "enable", "host", true, true}, nil
	default:
		return runtimeSchema{}, errConfiguration
	}
}

// relaySignIn names the relay's user and the file with its password. The server sends
// without AUTH when the file is missing, so its pod requires the Secret. The setup
// refuses a malformed password before the server starts.
func (s runtimeSchema) relaySignIn(username string) map[string]any {
	password := map[string]any{"@type": "File", "filePath": relayPasswordPath}
	if s.relayAuthObject {
		return map[string]any{"auth": map[string]any{"@type": "Basic", "username": username, "secret": password}}
	}
	return map[string]any{"authUsername": username, "authSecret": password}
}

// nativeSchemaBool refuses omitted, null, foreign and mixed schema properties.
func nativeSchemaBool(chosen, foreign json.RawMessage) (bool, error) {
	var value bool
	if len(foreign) != 0 || len(chosen) == 0 || bytes.Equal(bytes.TrimSpace(chosen), []byte("null")) || json.Unmarshal(chosen, &value) != nil {
		return false, errConfiguration
	}
	return value, nil
}

// verifyRuntimeTools refuses a server or CLI of another version before store access.
func verifyRuntimeTools(ctx context.Context, runtime bootstrapRuntime, profile runtimeSchema) error {
	for _, tool := range []struct{ path, version string }{
		{runtime.server, profile.version},
		{runtime.cli, "stalwart-cli " + profile.cli},
	} {
		if verifyToolVersion(ctx, tool.path, tool.version) != nil {
			return errConfiguration
		}
	}
	return nil
}

// verifyV1Tools accepts the server and CLI of one 1.x schema, never a mixture.
func verifyV1Tools(ctx context.Context, runtime bootstrapRuntime) bool {
	return slices.ContainsFunc([]string{"1.2.1", "1.3.2"}, func(version string) bool {
		profile, err := schemaFor(version)
		return err == nil && verifyRuntimeTools(ctx, runtime, profile) == nil
	})
}

func verifyToolVersion(ctx context.Context, path, version string) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, path, "--version")
	// An inherited CONFIG_PATH would start the server instead.
	command.Env = []string{"PATH=/usr/local/bin:/usr/bin:/bin"}
	var output boundedOutput
	command.Stdout, command.Stderr, command.WaitDelay = &output, &output, time.Second
	if command.Run() != nil || string(bytes.TrimSpace(output.Bytes())) != version {
		return errConfiguration
	}
	return nil
}

// httpSettings keeps transport identity explicit in both native representations.
func httpSettings(v inputs, profile runtimeSchema) map[string]any {
	value := map[string]any{
		"allowedEndpoints":  uploadRule(v.accountIDs[v.Maintainer]),
		"usePermissiveCors": false,
	}
	if profile.v1 {
		source := "peer"
		if v.UseForwardedClientIP {
			source = "xForwardedFor"
		}
		value["clientIpSource"], value["forwardedHops"] = source, 1
	} else {
		value["useXForwarded"] = v.UseForwardedClientIP
	}
	return value
}

// inventoryRequestFor requests fields of the selected native API, never both.
func inventoryRequestFor(version string) ([]byte, error) {
	profile, err := schemaFor(version)
	if err != nil {
		return nil, err
	}
	request := bytes.Clone(inventoryRequest)
	if profile.v1 {
		request = bytes.ReplaceAll(request, []byte(`"tlsImplicit"`), []byte(`"implicitTls"`))
		request = bytes.ReplaceAll(request, []byte(`"enabled"`), []byte(`"enable"`))
	}
	return request, nil
}

// mailboxPermissionsFor applies the audited normal-user permission delta only.
// The mail rules and sender lists of 1.2 stay out: filters are Sieve scripts here.
func mailboxPermissionsFor(profile runtimeSchema) map[string]bool {
	permissions := normalMailboxPermissions()
	if profile.v1 {
		for _, name := range []string{"jmapPrincipalCreate", "jmapPrincipalDestroy", "jmapPrincipalUpdate", "sysArchivedItemCreate", "sysSpamTrainingSampleUpdate"} {
			delete(permissions, name)
		}
		for _, name := range []string{"imapMetadataGet", "imapMetadataPrivate", "imapMetadataSet", "jmapMetadataGet", "jmapMetadataPrivate", "jmapMetadataSet", "sysOAuthGrantDestroy", "sysOAuthGrantGet", "sysOAuthGrantQuery"} {
			permissions[name] = true
		}
	}
	return permissions
}

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/devantler-tech/platform/internal/mailreplies"
)

// privateInput reads a bounded input without including its contents in errors.
func privateInput(dir, name string, limit int64) (data []byte, result error) {
	// Projected Kubernetes Secrets use symlinks; require the resolved target to
	// remain under the private input directory rather than rejecting projections.
	root, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return nil, errConfiguration
	}
	path, err := filepath.EvalSymlinks(filepath.Join(dir, name))
	if err != nil {
		return nil, errConfiguration
	}
	rel, err := filepath.Rel(root, path)
	if err != nil || rel == ".." || len(rel) > 3 && rel[:3] == "../" {
		return nil, errConfiguration
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, errConfiguration
	}
	defer func() {
		if f.Close() != nil {
			data = nil
			result = errConfiguration
		}
	}()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0027 != 0 {
		return nil, errConfiguration
	}
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || int64(len(b)) > limit {
		return nil, errConfiguration
	}
	return b, nil
}

// loadInputs validates the settings and credential files needed for configuration.
func loadInputs(dir string) (inputs, error) { return loadDeploymentInputs(dir, deploymentNames{}) }

func loadDeploymentInputs(dir string, names deploymentNames) (inputs, error) {
	var placeholders map[string]string
	if names.oidcIssuer.value != "" {
		// The initial validation checks the stored local settings, even when
		// deployment flags override them. The OIDC plan omits account passwords.
		placeholders = map[string]string{
			"administrator-password": strings.Repeat("administratorplaceholder", 2),
			"maintainer-password":    checkPlaceholders["maintainer-password"],
			"agent-password":         checkPlaceholders["agent-password"],
		}
	}
	v, err := readInputs(dir, placeholders)
	if err != nil {
		return inputs{}, err
	}
	names.apply(&v)
	return v, nil
}

// readInputs is loadInputs, except that a credential named in placeholders takes
// that value and its file is never opened.
func readInputs(dir string, placeholders map[string]string) (inputs, error) {
	var v inputs
	fail := func() (inputs, error) { return inputs{}, errConfiguration }
	b, err := privateInput(dir, "settings.json", 4096)
	if err != nil {
		return fail()
	}
	d := json.NewDecoder(bytes.NewReader(b))
	start, err := d.Token()
	if err != nil || start != json.Delim('{') {
		return fail()
	}
	seen := map[string]bool{}
	for d.More() {
		key, keyErr := d.Token()
		name, ok := key.(string)
		if keyErr != nil || !ok || seen[name] {
			return fail()
		}
		seen[name] = true
		if name == "useForwardedClientIP" || name == "useProxyClientIP" || name == "bookkeeperReceiptRouting" {
			value, decodeErr := d.Token()
			enabled, valid := value.(bool)
			if decodeErr != nil || !valid {
				return fail()
			}
			switch name {
			case "useForwardedClientIP":
				v.UseForwardedClientIP = enabled
			case "useProxyClientIP":
				v.UseProxyClientIP = enabled
			case "bookkeeperReceiptRouting":
				v.BookkeeperReceiptRouting = enabled
			}
			continue
		}
		if name == "maintainerAliases" || name == "agentAliases" {
			var aliases []string
			if d.Decode(&aliases) != nil || aliases == nil {
				return fail()
			}
			if name == "maintainerAliases" {
				v.MaintainerAliases = aliases
			} else {
				v.AgentAliases = aliases
			}
			continue
		}
		var target *string
		switch name {
		case "runtimeVersion":
			target = &v.RuntimeVersion
		case "domain":
			target = &v.Domain
		case "hostname":
			target = &v.Hostname
		case "maintainer":
			target = &v.Maintainer
		case "agent":
			target = &v.Agent
		case "agentPreviousName":
			target = &v.AgentPreviousName
		case "administrator":
			target = &v.Administrator
		default:
			return fail()
		}
		var value json.RawMessage
		if d.Decode(&value) != nil || string(value) == "null" || json.Unmarshal(value, target) != nil {
			return fail()
		}
		if name == "agentPreviousName" && *target == "" {
			return fail()
		}
	}
	end, err := d.Token()
	if err != nil || end != json.Delim('}') || d.Decode(new(any)) != io.EOF {
		return fail()
	}
	for _, target := range []struct {
		name  string
		value *string
	}{
		{"administrator-password", &v.administratorPassword}, {"maintainer-password", &v.maintainerPassword}, {"agent-password", &v.agentPassword},
		{"relay-username", &v.relayUsername}, {"relay-password", &v.relayPassword},
	} {
		if value, ok := placeholders[target.name]; ok {
			*target.value = value
			continue
		}
		b, err = privateInput(dir, target.name, 128)
		if err != nil {
			return fail()
		}
		*target.value = string(b)
	}
	if seen["runtimeVersion"] && v.RuntimeVersion == "" {
		return fail()
	}
	aliases, present, err := maintainerAliasesInput(dir, v.Domain, v.Maintainer)
	if err != nil {
		return fail()
	}
	if present {
		// The maintainer keeps the domain's aliases in OpenBao (#5481). When
		// that list is mounted it is the single source and replaces any
		// aliases the settings still carry.
		v.MaintainerAliases = aliases
	}
	if _, err = render(v); err != nil {
		return fail()
	}
	return v, nil
}

// maintainerAliasesInput reads the optional `maintainer-aliases` input: the
// maintainer's other addresses on the domain, exactly as kept in OpenBao, as
// either a JSON array of strings or a list separated by commas or whitespace.
// Every entry must be a full address on the mailbox domain, and no address may
// repeat. The maintainer's own address, if listed, is not an alias and is
// skipped. An empty list manages an empty alias set. Alias names are validated
// with the settings' rules when rendered.
func maintainerAliasesInput(dir, domain, maintainer string) ([]string, bool, error) {
	if _, err := os.Lstat(filepath.Join(dir, "maintainer-aliases")); errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	b, err := privateInput(dir, "maintainer-aliases", 4096)
	if err != nil || bytes.ContainsRune(b, 0) {
		return nil, true, errConfiguration
	}
	text := strings.TrimSpace(string(b))
	var items []string
	if strings.HasPrefix(text, "[") {
		if json.Unmarshal([]byte(text), &items) != nil {
			return nil, true, errConfiguration
		}
	} else {
		items = strings.FieldsFunc(text, func(r rune) bool { return r == ',' || unicode.IsSpace(r) })
	}
	aliases := []string{}
	listed := map[string]bool{}
	for _, item := range items {
		local, host, ok := strings.Cut(strings.ToLower(strings.TrimSpace(item)), "@")
		if !ok || local == "" || host != domain || listed[local] {
			return nil, true, errConfiguration
		}
		listed[local] = true
		if local != maintainer {
			aliases = append(aliases, local)
		}
	}
	return aliases, true, nil
}

// command handles the Email configuration CLI without echoing private input values.
func command(args []string, log io.Writer) int {
	if len(args) > 0 && args[0] == "bootstrap" {
		return bootstrapCommand(args[1:], log)
	}
	if len(args) > 0 && args[0] == "answer" {
		return mailreplies.Command(args[1:], log)
	}
	if len(args) > 0 && args[0] == "spam-rules" {
		return spamRulesCommand(args[1:], log)
	}
	if len(args) > 0 && args[0] == "check" {
		return checkCommand(args[1:], log)
	}
	if len(args) > 0 && args[0] == "migrate" {
		return migrateCommand(args[1:], log)
	}
	if len(args) > 0 && args[0] == "retire" {
		return retireCommand(args[1:], log)
	}
	f := flag.NewFlagSet("private-mail-config", flag.ContinueOnError)
	f.SetOutput(io.Discard)
	dir := f.String("input-dir", "", "private mounted configuration")
	output := f.String("output-file", "", "new private plan in memory-backed storage")
	var proxy proxyOption
	f.Var(&proxy, "proxy-client-ip", "explicit deployment transport override")
	var mailProxy mailProxySourceOption
	f.Var(&mailProxy, "mail-proxy-source", "private IPv4 address of the mail load balancer")
	var names deploymentNames
	names.register(f)
	fail := func() int { _, _ = fmt.Fprintln(log, errConfiguration); return 2 }
	if f.Parse(args) != nil || f.NArg() != 0 || !filepath.IsAbs(*dir) || !filepath.IsAbs(*output) {
		return fail()
	}
	v, err := loadDeploymentInputs(*dir, names)
	if err != nil {
		return fail()
	}
	if proxy.value != nil {
		v.UseProxyClientIP = *proxy.value
	}
	v.mailProxySource = mailProxy.value
	inventory, err := privateInput(*dir, "listener-inventory.json", 65536)
	if err != nil || validateInventoryFor(inventory, v.RuntimeVersion) != nil || validateRecipientOwnership(inventory, v) != nil {
		return fail()
	}
	v.nativeOIDCInstalled = observesNativeOIDC(inventory)
	v.accountIDs, v.domainID, err = managedAccountIDs(inventory, v)
	if err != nil {
		return fail()
	}
	b, err := render(v)
	if err != nil {
		return fail()
	}
	parent, err := os.Stat(filepath.Dir(*output))
	if err != nil || !parent.IsDir() || parent.Mode().Perm()&0077 != 0 {
		return fail()
	}
	plan, err := os.OpenFile(*output, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return fail()
	}
	_, writeErr := plan.Write(b)
	closeErr := plan.Close()
	if writeErr != nil || closeErr != nil {
		_ = os.Remove(*output)
		return fail()
	}
	if _, err = fmt.Fprintln(log, "Email plan prepared; activation is separate."); err != nil {
		return 2
	}
	return 0
}

// main preserves the configuration command's exit status.
func main() { os.Exit(command(os.Args[1:], os.Stderr)) }

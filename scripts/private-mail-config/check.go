package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/devantler-tech/platform/internal/maildrift"
)

// Exit statuses of the drift check. Both failures fail the scheduled Job.
const (
	checkMatches = 0
	checkDrift   = 1
	checkUnknown = 2
)

var errExerciseRegistration = errors.New("disposable mail exercise registration present")

// checkCommand reads the serving configuration back and compares it with the
// declared plan. It reports drift without writing to the server.
func checkCommand(args []string, log io.Writer) int {
	f := flag.NewFlagSet("check", flag.ContinueOnError)
	f.SetOutput(io.Discard)
	dir := f.String("input-dir", "/etc/private-mail", "mounted private inputs")
	endpoint := f.String("url", "", "serving management endpoint, http://host:port")
	useAPIKey := f.Bool("api-key", false, "authenticate with the mounted drift-api-key file")
	var proxy proxyOption
	f.Var(&proxy, "proxy-client-ip", "explicit deployment transport override")
	var mailProxy mailProxySourceOption
	f.Var(&mailProxy, "mail-proxy-source", "private IPv4 address of the mail load balancer")
	var names deploymentNames
	names.register(f)
	unknown := func(reason string) int {
		_, _ = fmt.Fprintln(log, "Email configuration check could not run:", reason)
		return checkUnknown
	}
	if f.Parse(args) != nil || f.NArg() != 0 || !filepath.IsAbs(*dir) || !validCheckEndpoint(*endpoint) {
		return unknown("invalid arguments")
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	ctx, timeout := context.WithTimeout(ctx, 2*time.Minute)
	defer timeout()
	v, err := loadCheckInputs(*dir, *useAPIKey)
	if err != nil {
		return unknown("private inputs")
	}
	var apiKey string
	if *useAPIKey {
		raw, err := privateInput(*dir, "drift-api-key", 256)
		apiKey = strings.TrimSpace(string(raw))
		if err != nil || !driftAPIKeyPattern.MatchString(apiKey) {
			return unknown("private inputs")
		}
	}
	if proxy.value != nil {
		v.UseProxyClientIP = *proxy.value
	}
	v.mailProxySource = mailProxy.value
	names.apply(&v)
	profile, err := schemaFor(v.RuntimeVersion)
	if err != nil {
		return unknown("runtime version")
	}
	transport := &http.Transport{Proxy: nil, DialContext: (&net.Dialer{Timeout: 2 * time.Second}).DialContext, DisableKeepAlives: true}
	defer transport.CloseIdleConnections()
	m := management{
		client: &http.Client{Transport: transport, Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		url:    *endpoint, user: v.Administrator + "@" + v.Domain, password: v.administratorPassword, apiKey: apiKey,
		checkExerciseRegistration: profile.v1 && v.webmailHostname != "",
	}
	request, err := inventoryRequestFor(v.RuntimeVersion)
	if err != nil {
		return unknown("runtime version")
	}
	if !reachable(ctx, *endpoint) {
		return unknown("server unreachable")
	}
	inventory, err := m.request(ctx, "/jmap", request)
	if err != nil {
		var failure managementRequestError
		if errors.As(err, &failure) {
			return unknown(fmt.Sprintf("inventory read (%s)", failure))
		}
		return unknown("inventory read")
	}
	// An unexpected listener, application or recipient is itself drift.
	if validateInventoryFor(inventory, v.RuntimeVersion) != nil || validateRecipientOwnership(inventory, v) != nil {
		_, _ = fmt.Fprintln(log, "Email configuration drift: the serving inventory differs from the declared one.")
		return checkDrift
	}
	v.nativeOIDCInstalled = observesNativeOIDC(inventory)
	if v.accountIDs, v.domainID, err = managedAccountIDs(inventory, v); err != nil {
		_, _ = fmt.Fprintln(log, "Email configuration drift: the managed accounts differ from the declared ones.")
		return checkDrift
	}
	plan, err := render(v)
	if err != nil {
		return unknown("plan")
	}
	if err := m.verify(ctx, plan); err != nil {
		if ctx.Err() != nil {
			return unknown("timed out")
		}
		if errors.Is(err, errExerciseRegistration) {
			_, _ = fmt.Fprintln(log, maildrift.DetectedLog)
			return checkDrift
		}
		// Readback does not separate a mismatch from an unreadable setting. The
		// object name is not private; its values are never printed.
		object := "a setting"
		var named objectError
		if errors.As(err, &named) && objectNamePattern.MatchString(named.object) {
			object = named.object
		}
		_, _ = fmt.Fprintf(log, "Email configuration drift in %s: it differs from the declared configuration or could not be read; the next start restores it.\n", object)
		return checkDrift
	}
	// Last, because a start does not remove it: it must not hide another drift. Its
	// name is private.
	if undeclaredAccount(inventory, v.accountIDs) {
		_, _ = fmt.Fprintln(log, "Email configuration drift: the server holds an account that is not declared.")
		return checkDrift
	}
	if v.oidcIssuer != "" {
		matches, err := m.discoversMailIssuer(ctx, v.Domain, v.oidcIssuer)
		if err != nil {
			return unknown("browser sign-in discovery")
		}
		if !matches {
			_, _ = fmt.Fprintln(log, "Email sign-in drift: Stalwart is not serving the declared identity provider. Reload settings after the provider is available.")
			return checkDrift
		}
	}
	if m.checkExerciseRegistration {
		if _, err := fmt.Fprintln(log, maildrift.CapabilityLog); err != nil {
			return checkUnknown
		}
	}
	if _, err := fmt.Fprintln(log, "Email configuration matches the declared configuration."); err != nil {
		return checkUnknown
	}
	return checkMatches
}

// Browser discovery reads Stalwart's loaded directory. Reading the registry
// alone can pass while discovery remains unavailable after a provider outage.
func (m management) discoversMailIssuer(ctx context.Context, domain, issuer string) (bool, error) {
	const maxMetadataBytes = 65536
	// Discovery selects the directory by domain. The local part needs no account.
	endpoint := m.url + "/api/discover/" + url.PathEscape("mail-sso-probe@"+domain)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return false, err
	}
	resp, err := m.client.Do(req)
	if err != nil {
		return false, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return false, errConfiguration
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxMetadataBytes+1))
	var metadata struct {
		Issuer                string `json:"issuer"`
		AuthorizationEndpoint string `json:"authorization_endpoint"`
	}
	if err != nil || len(raw) > maxMetadataBytes || json.Unmarshal(raw, &metadata) != nil || metadata.AuthorizationEndpoint == "" {
		return false, errConfiguration
	}
	return metadata.Issuer == issuer && metadata.AuthorizationEndpoint == issuer+"/auth", nil
}

// checkPlaceholders stand in for the credentials the check is not given. The
// readback compares no password and no relay secret, so they only satisfy the
// plan's format rules: the check sends none of them anywhere.
var checkPlaceholders = map[string]string{
	"maintainer-password": strings.Repeat("maintainerplaceholder", 2),
	"agent-password":      strings.Repeat("agentplaceholder", 3),
	"relay-password":      "B" + strings.Repeat("A", 43),
}

var driftAPIKeyPattern = regexp.MustCompile(`^API_[A-Za-z0-9_-]+$`)

// loadCheckInputs requires the aliases and reads the administrator password
// only for password authentication. Readback compares neither credential.
func loadCheckInputs(dir string, useAPIKey bool) (inputs, error) {
	if _, err := os.Lstat(filepath.Join(dir, "maintainer-aliases")); err != nil {
		return inputs{}, errConfiguration
	}
	placeholders := checkPlaceholders
	if useAPIKey {
		placeholders = maps.Clone(checkPlaceholders)
		placeholders["administrator-password"] = strings.Repeat("administratorplaceholder", 2)
	}
	return readInputs(dir, placeholders)
}

// checkConnectWait is how long the check waits for the server to accept a
// connection. Every run is a new pod with its own network identity, and the
// server's node drops its packets until it has learned that identity.
var checkConnectWait = 30 * time.Second

// reachable waits until the server accepts a connection. Only connecting is tried
// again: the server is asked once, and whatever it answers is reported.
func reachable(ctx context.Context, endpoint string) bool {
	u, err := url.Parse(endpoint)
	if err != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, checkConnectWait)
	defer cancel()
	dialer := net.Dialer{Timeout: 2 * time.Second}
	for {
		connection, err := dialer.DialContext(ctx, "tcp", u.Host)
		if err == nil {
			_ = connection.Close()
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// objectError names the registry object whose readback failed.
type objectError struct {
	object string
	err    error
}

func (e objectError) Error() string { return e.object + ": " + e.err.Error() }
func (e objectError) Unwrap() error { return e.err }

var objectNamePattern = regexp.MustCompile(`^[A-Z][A-Za-z]{1,63}$`)

// validCheckEndpoint accepts only a plain http://host:port origin. The check
// runs inside the cluster against the management listener.
func validCheckEndpoint(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" || u.User != nil || u.Host == "" || u.Port() == "" || u.Hostname() == "" {
		return false
	}
	return u.Path == "" && !u.ForceQuery && u.RawQuery == "" && u.Fragment == "" && u.Opaque == ""
}

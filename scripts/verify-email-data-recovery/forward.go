package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os/exec"
	"regexp"
	"strconv"
	"sync"
	"time"
)

var forwardAddressPattern = regexp.MustCompile(`^Forwarding from 127\.0\.0\.1:([0-9]{1,5}) -> 8080$`)

var (
	errSessionJSON    = errors.New("session-json")
	errSessionAccount = errors.New("session-account")
)

func forwardPort(line string) (string, bool) {
	match := forwardAddressPattern.FindStringSubmatch(line)
	if len(match) != 2 {
		return "", false
	}
	port, err := strconv.Atoi(match[1])
	return match[1], err == nil && port > 0 && port <= 65535
}
func sessionAccount(data []byte, expected string) (string, error) {
	var session object
	if json.Unmarshal(data, &session) != nil {
		return "", errSessionJSON
	}
	account := text(child(session, "primaryAccounts"), "urn:ietf:params:jmap:mail")
	accounts := child(session, "accounts")
	entry, ok := accounts[account].(map[string]any)
	if !mailboxIDPattern.MatchString(account) || (expected != "" && expected != account) || !ok || (entry["isReadOnly"] != nil && entry["isReadOnly"] != false) {
		return "", errSessionAccount
	}
	return account, nil
}
func (c *mailboxClient) session(ctx context.Context) error {
	data, err := c.request(ctx, http.MethodGet, "/jmap/session", "", nil)
	if err != nil {
		return err
	}
	account, err := sessionAccount(data, c.account)
	if err != nil {
		return err
	}
	c.account = account
	return nil
}

// Report an allow-listed transport or session result. Response bodies,
// redirects and mailbox identities never enter the workflow receipt.
func sourceSessionFailure(err error) string {
	switch {
	case errors.Is(err, errMailboxTransport):
		return "source-session-transport"
	case errors.Is(err, errMailboxResponse):
		return "source-session-response"
	case errors.Is(err, errSessionJSON):
		return "source-session-json"
	case errors.Is(err, errSessionAccount):
		return "source-session-account"
	}
	var status mailboxHTTPStatus
	if errors.As(err, &status) {
		switch status {
		case http.StatusUnauthorized:
			return "source-session-unauthorized"
		// The mail server answers a first factor alone with 402.
		case http.StatusPaymentRequired:
			return "source-session-second-factor"
		case http.StatusForbidden:
			return "source-session-forbidden"
		case http.StatusNotFound:
			return "source-session-not-found"
		default:
			return "source-session-http"
		}
	}
	return "source-session"
}

// readerHealth samples the fixed readiness URL without credentials.
// Its body is ignored; the client's redirect and proxy refusals still apply.
func readerHealth(ctx context.Context, c *mailboxClient) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.endpoint+"/healthz/ready", nil)
	if err != nil {
		return 0, errors.New("health-request")
	}
	response, err := c.http.Do(req)
	if err != nil {
		return 0, errors.New("health-transport")
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode < 100 || response.StatusCode > 599 {
		return 0, errors.New("health-status")
	}
	return response.StatusCode, nil
}

// A connection before the reader starts listening can close kubectl's entire
// forwarding stream. Reopen it through the same identity check on transport
// failure. An HTTP response means the tunnel can still carry the next probe.
func waitReaderReady(ctx context.Context, endpoint string, stop func(), reopen func(context.Context) (string, func(), error)) (string, func(), error) {
	err := waitRecovery(ctx, 90*time.Second, func() (bool, error) {
		if stop == nil {
			var err error
			endpoint, stop, err = reopen(ctx)
			if err != nil {
				return false, err
			}
		}
		probe, err := newMailboxClient(endpoint, "unused-readiness-probe")
		if err != nil {
			return false, err
		}
		status, err := readerHealth(ctx, probe)
		if err != nil {
			stop()
			stop = nil
			return false, nil
		}
		return status == http.StatusOK, nil
	})
	if err != nil {
		if stop != nil {
			stop()
		}
		return "", nil, err
	}
	return endpoint, stop, nil
}

// kubectl's forwarding stream stays private. The only address it may supply is
// its own ephemeral IPv4 loopback port; neither the JMAP session nor a backup
// can select a destination for the account credential.
func (d *recoveryDriver) forward(ctx context.Context, ns, pod, uid string) (string, func(), error) {
	verify := func() error {
		if ns == "private-mail" && pod == "private-mail-0" && uid == d.source.podUID {
			o, found, err := d.lookup(ctx, "Pod", pod, ns)
			if err != nil || !found || text(child(o, "metadata"), "uid") != uid {
				return errors.New("forward-source")
			}
			return nil
		}
		ref := ownedReference{kind: "Pod", name: pod, namespace: ns, uid: uid}
		want := recoveryReader(d.i, d.image)
		if d.i.migrates() && pod == "server" {
			want = rehearsalServer(d.i, d.candidate)
		} else if pod != "reader" {
			return errors.New("forward-scope")
		}
		if ns != d.i.namespace {
			return errors.New("forward-scope")
		}
		o, err := d.owned(ctx, ref)
		if err != nil || !admittedRecoveryObject(want, o) {
			return errors.New("forward-reader")
		}
		return nil
	}
	if err := verify(); err != nil {
		return "", nil, err
	}
	// Only stop ends the forwarding: a cancelled run still needs it to remove its
	// own message from the source.
	childCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	cmd := exec.CommandContext(childCtx, "kubectl", "--context=admin@prod", "--namespace="+ns, "port-forward", "pod/"+pod, "0:8080", "--address=127.0.0.1", "--pod-running-timeout=15s")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		return "", nil, errors.New("forward-pipe")
	}
	cmd.Stderr = io.Discard
	if cmd.Start() != nil {
		cancel()
		return "", nil, errors.New("forward-start")
	}
	ready := make(chan string, 1)
	done := make(chan struct{})
	go func() {
		scanner := bufio.NewScanner(stdout)
		scanner.Buffer(make([]byte, 1024), 4096)
		for scanner.Scan() {
			if port, ok := forwardPort(scanner.Text()); ok {
				select {
				case ready <- port:
				default:
				}
			}
		}
		_ = cmd.Wait()
		close(done)
	}()
	var once sync.Once
	stop := func() { once.Do(func() { cancel(); <-done }) }
	select {
	case port := <-ready:
		if err := verify(); err != nil {
			stop()
			return "", nil, err
		}
		return "http://127.0.0.1:" + port, stop, nil
	case <-done:
		stop()
		return "", nil, errors.New("forward-exited")
	case <-ctx.Done():
		stop()
		return "", nil, errors.New("forward-cancelled")
	case <-time.After(15 * time.Second):
		stop()
		return "", nil, errors.New("forward-timeout")
	}
}

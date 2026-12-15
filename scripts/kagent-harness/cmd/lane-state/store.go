package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	stateFolder  = "/memory/"
	stateObject  = stateFolder + "state.tar"
	signInFolder = "/sign-in/"
	signInObject = signInFolder + "auth.json"
	leaseLength  = 4 * time.Hour
)

var leaseTime = fmt.Sprintf("Second-%d", leaseLength/time.Second)

// Every provider's Agent of one role shares the role's store. A run that finds
// another run's lease waits for it, checking every leaseRetry, for leaseWait,
// and then fails without starting its agent. The store cannot say why it is
// still busy: a live run may outlast the lease, since it renews it every two
// hours (keepLease); live runs may have taken it one after another (a waiter
// has no turn); an interrupted save may have left it endless, or a holder may
// have died after renewing, since a lease lasts its length from the last
// renewal. Failing keeps two runs from writing at once whatever the cause.
//
// The wait is short because a waiting run holds one of the pool's few workers
// for all of it (platform#6903). While one run of a role went on for hours,
// the role's later firings each took a worker and waited, until no worker was
// left for the other role's runs or for the golden actor a deploy's new
// template needs, and the deploy timed out. A firing that finds its role busy
// gives up its worker after a few minutes, which is enough for a finishing run
// to save and release, and the role's next firing tries again.
var (
	leaseRetry = time.Minute
	leaseWait  = 10 * time.Minute
	// A held lease is renewed at half its length.
	leaseRenewal = leaseLength / 2
)

// A store holds one object in one folder, and its lease is on the folder: the
// role's memory, or the sign-in of a provider that signs in with a plan.
type stateStore struct {
	url    url.URL
	client *http.Client
	folder string
	object string
	holds  string
}

type stateLease struct {
	store *stateStore
	owner string
	token string
}

func parseStoreOrigin(address string) (*url.URL, error) {
	base, err := url.Parse(address)
	if err != nil || base.Scheme != "http" || base.Hostname() == "" || base.User != nil ||
		(base.Path != "" && base.Path != "/") || base.RawQuery != "" || base.Fragment != "" {
		return nil, errors.New("the state store must be a plain HTTP origin")
	}
	return base, nil
}

func newStore(address string) (*stateStore, error) {
	return openStore(address, stateFolder, stateObject, "the role's memory")
}

func newSignInStore(address string) (*stateStore, error) {
	return openStore(address, signInFolder, signInObject, "the sign-in")
}

func openStore(address, folder, object, holds string) (*stateStore, error) {
	base, err := parseStoreOrigin(address)
	if err != nil {
		return nil, err
	}
	// The Agent Substrate gateway injects the real credential for this origin.
	// Keep redirects and explicit HTTP proxies out of the request path.
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.MaxConnsPerHost = 1
	client := &http.Client{
		Transport: transport, Timeout: 2 * time.Minute,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return &stateStore{url: *base, client: client, folder: folder, object: object, holds: holds}, nil
}

func (s *stateStore) request(ctx context.Context, method, path string, body io.Reader, headers http.Header) (*http.Response, error) {
	// Like the API lane's curl helper, open native WebDAV requests with
	// OPTIONS so the gateway classifies their connection as HTTP.
	switch method {
	case "PROPFIND", "MKCOL", "LOCK", "UNLOCK":
		opening, err := s.request(ctx, http.MethodOptions, "/", nil, nil)
		if err != nil {
			return nil, err
		}
		if err := closeResponse(opening, http.StatusOK, http.StatusNoContent); err != nil {
			return nil, fmt.Errorf("open WebDAV connection: %w", err)
		}
	}
	destination := s.url
	destination.Path = path
	request, err := http.NewRequestWithContext(ctx, method, destination.String(), body)
	if err != nil {
		return nil, err
	}
	if section, ok := body.(*io.SectionReader); ok {
		request.ContentLength = section.Size()
	}
	request.Header.Set("Authorization", "Basic kagent-credential-injected")
	for name, values := range headers {
		request.Header[name] = values
	}
	return s.client.Do(request)
}

func closeResponse(response *http.Response, expected ...int) error {
	_, err := io.Copy(io.Discard, response.Body)
	err = errors.Join(err, response.Body.Close())
	for _, status := range expected {
		if response.StatusCode == status {
			return err
		}
	}
	return errors.Join(err, fmt.Errorf("WebDAV returned HTTP %d", response.StatusCode))
}

func (s *stateStore) acquire(ctx context.Context, notice io.Writer) (*stateLease, error) {
	// The folder check, each retry's preflight and LOCK, and the wait between
	// retries share one deadline so a contended run gives its worker back.
	waitCtx, cancelWait := context.WithTimeout(ctx, leaseWait)
	defer cancelWait()
	response, err := s.request(waitCtx, "PROPFIND", s.folder, nil, http.Header{"Depth": {"0"}})
	if err != nil {
		return nil, err
	}
	missing := response.StatusCode == http.StatusNotFound
	if err := closeResponse(response, http.StatusMultiStatus, http.StatusNotFound); err != nil {
		return nil, err
	}
	if missing {
		response, err := s.request(waitCtx, "MKCOL", s.folder, nil, nil)
		if err != nil {
			return nil, err
		}
		if err := closeResponse(response, http.StatusCreated, http.StatusMethodNotAllowed); err != nil {
			return nil, err
		}
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return nil, err
	}
	lease := &stateLease{store: s, owner: "lane-" + hex.EncodeToString(nonce[:])}
	body := `<lockinfo xmlns="DAV:"><lockscope><exclusive/></lockscope><locktype><write/></locktype><owner>` + lease.owner + `</owner></lockinfo>`
	for waited := false; ; waited = true {
		if err = waitCtx.Err(); err != nil {
			break
		}
		response, err = s.request(waitCtx, "LOCK", s.folder, strings.NewReader(body),
			http.Header{"Timeout": {leaseTime}, "Content-Type": {"application/xml"}})
		if err != nil || response.StatusCode != http.StatusLocked {
			break
		}
		if err = closeResponse(response, http.StatusLocked); err != nil {
			break
		}
		if !waited {
			_, _ = fmt.Fprintf(notice, "lane-state: another run holds %s; waiting up to %s for it\n", s.holds, leaseWait)
		}
		retry := time.NewTimer(leaseRetry)
		select {
		case <-waitCtx.Done():
			retry.Stop()
		case <-retry.C:
		}
	}
	if err != nil {
		if ctx.Err() == nil && errors.Is(waitCtx.Err(), context.DeadlineExceeded) {
			return nil, fmt.Errorf("the store has been busy for %s", leaseWait)
		}
		return nil, err
	}
	lease.token = response.Header.Get("Lock-Token")
	number, err := strconv.ParseInt(strings.Trim(lease.token, "<>"), 10, 64)
	clock, clockErr := http.ParseTime(response.Header.Get("Date"))
	if err != nil || clockErr != nil || number <= 0 || lease.token != fmt.Sprintf("<%d>", number) {
		_ = response.Body.Close()
		return nil, fmt.Errorf("cannot safely identify the lease (HTTP %d)", response.StatusCode)
	}
	if err := lease.validate(response, leaseTime); err != nil {
		return nil, err
	}
	// A run that cannot use the lease gives it back, so it does not keep the
	// role's later runs out for the lease's length.
	if err := lease.awaitSafeToken(ctx, number, clock); err != nil {
		release, cancelRelease := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancelRelease()
		return nil, errors.Join(err, lease.releaseIfStillOwned(release))
	}
	return lease, nil
}

// releaseIfStillOwned releases the lease only once the store has just confirmed
// that this run still owns it. UNLOCK matches the token alone, and a restart
// during the token-safety wait can issue the same token to another run, whose
// lease an unconfirmed UNLOCK would end. A lease it cannot confirm is kept and
// expires on its own.
func (l *stateLease) releaseIfStillOwned(ctx context.Context) error {
	if _, err := l.refresh(ctx, leaseTime); err != nil {
		return fmt.Errorf("kept the lease, whose ownership the store did not confirm: %w", err)
	}
	return l.unlock(ctx)
}

// awaitSafeToken waits until the lease's numeric token cannot also name a lease
// the store issued before a restart. The run already holds the lease while it
// waits, so the wait is not bounded by leaseWait.
func (l *stateLease) awaitSafeToken(ctx context.Context, number int64, clock time.Time) error {
	// The server can reuse a numeric token after a restart. Follow its Date
	// header and the existing lane's one-minute clock-skew guard before using it.
	safeAt := time.Unix(number, 0).Add(61 * time.Second)
	delay := safeAt.Sub(clock)
	if delay > 10*time.Minute {
		return errors.New("the lease token is too far ahead of the store clock")
	}
	if delay <= 0 {
		return nil
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
	}
	clock, err := l.refresh(ctx, leaseTime)
	if err != nil || clock.Before(safeAt) {
		return errors.Join(err, errors.New("the lease token did not become safe"))
	}
	return nil
}

func (l *stateLease) validate(response *http.Response, timeout string) (err error) {
	defer func() { err = errors.Join(err, response.Body.Close()) }()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("WebDAV returned HTTP %d", response.StatusCode)
	}
	var lockDiscovery struct {
		Active []struct {
			Owner   string `xml:"owner"`
			Timeout string `xml:"timeout"`
		} `xml:"lockdiscovery>activelock"`
	}
	if err := xml.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&lockDiscovery); err != nil {
		return err
	}
	if len(lockDiscovery.Active) != 1 || lockDiscovery.Active[0].Owner != l.owner {
		return errors.New("the store did not confirm the requested lease")
	}
	// The pinned rclone reports an infinite WebDAV lock as Second-0.
	reported := lockDiscovery.Active[0].Timeout
	if reported == "Second-0" {
		reported = "Infinite"
	}
	if reported != timeout {
		return errors.New("the store returned a different lease duration")
	}
	if token := response.Header.Get("Lock-Token"); token != "" && token != l.token {
		return errors.New("the store returned a different lease token")
	}
	return nil
}

func (l *stateLease) refresh(ctx context.Context, timeout string) (time.Time, error) {
	response, err := l.store.request(ctx, "LOCK", l.store.folder, nil,
		http.Header{"Timeout": {timeout}, "If": {"(" + l.token + ")"}})
	if err != nil {
		return time.Time{}, err
	}
	clock, clockErr := http.ParseTime(response.Header.Get("Date"))
	return clock, errors.Join(l.validate(response, timeout), clockErr)
}

func (l *stateLease) unlock(ctx context.Context) error {
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		response, requestErr := l.store.request(ctx, "UNLOCK", l.store.folder, nil,
			http.Header{"Lock-Token": {l.token}})
		err = requestErr
		if err == nil {
			err = closeResponse(response, http.StatusNoContent)
			if err == nil || response.StatusCode < 500 {
				break
			}
		}
		if ctx.Err() != nil {
			break
		}
	}
	return err
}

func (s *stateStore) restore(ctx context.Context, workspace string) (err error) {
	response, err := s.request(ctx, http.MethodGet, s.object, nil, nil)
	if err != nil {
		return err
	}
	if response.StatusCode == http.StatusNotFound {
		return closeResponse(response, http.StatusNotFound)
	}
	if response.StatusCode != http.StatusOK {
		return closeResponse(response, http.StatusOK)
	}
	defer func() { err = errors.Join(err, response.Body.Close()) }()
	return restoreArchive(workspace, response.Body)
}

// read returns the store's object, at most limit bytes, or nil when it has none.
func (s *stateStore) read(ctx context.Context, limit int64) (data []byte, err error) {
	response, err := s.request(ctx, http.MethodGet, s.object, nil, nil)
	if err != nil {
		return nil, err
	}
	if response.StatusCode == http.StatusNotFound {
		return nil, closeResponse(response, http.StatusNotFound)
	}
	if response.StatusCode != http.StatusOK {
		return nil, closeResponse(response, http.StatusOK)
	}
	defer func() { err = errors.Join(err, response.Body.Close()) }()
	data, err = io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err == nil && int64(len(data)) > limit {
		return nil, fmt.Errorf("the stored object is larger than %d bytes", limit)
	}
	return data, err
}

func (l *stateLease) save(ctx context.Context, archive string) (err error) {
	file, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	return l.put(ctx, io.NewSectionReader(file, 0, info.Size()), "application/x-tar")
}

// put replaces the store's object under the lease.
func (l *stateLease) put(ctx context.Context, body *io.SectionReader, contentType string) error {
	response, err := l.store.request(ctx, http.MethodPut, l.store.object, body,
		http.Header{"If": {"(" + l.token + ")"}, "Content-Type": {contentType}})
	if err != nil {
		return err
	}
	return closeResponse(response, http.StatusCreated, http.StatusNoContent)
}

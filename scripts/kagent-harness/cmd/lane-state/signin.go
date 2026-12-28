package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// The image links /etc/codex/requirements.toml, the one Codex configuration
// layer above the provider kagent's driver names for each thread, to this file.
// Only a run that signs in with a ChatGPT plan writes it: there it replaces the
// driver's provider with OpenAI's own, which uses the sign-in. Every other Codex
// run removes it, and Codex reads a missing file as no requirements.
var codexRequirements = "/tmp/codex-requirements.toml"

const signInRequirements = `# Written by lane-state for a run that signs in with a ChatGPT plan.
[model_providers.kagent-openai]
name = "OpenAI"
wire_api = "responses"
requires_openai_auth = true

# Asks before the turn ends whether the run goes on (sendback.go).
[features]
hooks = true
[hooks]
managed_dir = "/usr/local/bin"
[[hooks.Stop]]
[[hooks.Stop.hooks]]
type = "command"
command = "/usr/local/bin/lane-state --stop-hook"
timeout = 120
`

// A sign-in file is a few kilobytes of tokens.
const maxSignIn = 1 << 20

// The save and the release each have their own time, so a slow save never
// leaves the release too little time and the lease endless.
var signInSaveTime, signInReleaseTime = time.Minute, 30 * time.Second

// How often a run that holds the sign-in looks whether Codex renewed it.
var signInCheck = 10 * time.Second

// signInShareVariable is how long the access token of a sign-in has to last from
// the start of a run for the run to use a copy of it. Codex renews a sign-in five
// minutes before its access token ends, so no run renews one that lasts longer
// than the run. The value has to be longer than a run and its wait for memory.
// Without it, or while it is no duration, every run holds the sign-in.
const signInShareVariable = "LANE_SIGN_IN_SHARE"

// A Codex run of a provider that signs in with a plan holds the provider's one
// sign-in for the whole run, unless the sign-in lasts longer than any run
// (signInShareVariable). Then the run gets a copy without the refresh token and
// holds nothing, so runs can work at the same time, and none can renew or spoil
// the stored one. A run that holds the sign-in may renew it: Codex refreshes
// it in place, and the refresh token it replaces can never be used again. So the
// new one is saved within seconds, under the same lease, because a run can be
// killed without a chance to save (platform#8900), and once more at the end if it
// changed since, whatever the run's outcome.
type signInSession struct {
	lease    *stateLease
	path     string
	original []byte
	// saved is the sign-in the store holds. Only the check for a renewed one
	// changes it while the run goes on (saveRenewals).
	saved  []byte
	notice io.Writer
	closed bool
	// shared is a run that works with a copy and no longer has the lease.
	shared bool
	// fact tells the run's report how long the sign-in lasts and how it is used.
	fact string
	// The lease is renewed from the moment it is taken, so the sign-in stays
	// held while the run waits for its role's memory and for the whole run.
	stopKeeping context.CancelFunc
	kept        <-chan error
	checked     <-chan struct{}
}

// keep renews the sign-in's lease until close and calls lost if a renewal
// fails, so the run stops before it could refresh a sign-in it cannot save. It
// also saves a sign-in that Codex renews in the meantime.
func (s *signInSession) keep(ctx context.Context, lost func()) {
	if s.shared {
		return
	}
	keepCtx, stop := context.WithCancel(ctx)
	result := make(chan error, 1)
	go func() {
		err := keepLease(keepCtx, s.lease)
		result <- err
		if err != nil {
			lost()
		}
	}()
	checked := make(chan struct{})
	go func() {
		defer close(checked)
		s.saveRenewals(keepCtx)
	}()
	s.stopKeeping, s.kept, s.checked = stop, result, checked
}

// saveRenewals saves the sign-in soon after each time Codex renews it, until ctx
// ends. A save that fails is tried again at the next check and does not stop the
// run: close makes the last attempt and reports it. A half-written file is no
// sign-in, so it waits for the next check too.
func (s *signInSession) saveRenewals(ctx context.Context) {
	check := time.NewTicker(signInCheck)
	defer check.Stop()
	for failed := false; ; {
		select {
		case <-ctx.Done():
			return
		case <-check.C:
		}
		current, err := readPrivate(s.path)
		if err != nil || !isSignIn(current) || bytes.Equal(current, s.saved) {
			continue
		}
		if err := s.saveRenewed(ctx, current); err != nil {
			if !failed {
				_, _ = fmt.Fprintf(s.notice, "lane-state: the renewed sign-in could not be saved yet: %v\n", err)
			}
			failed = true
			continue
		}
		failed = false
	}
}

// saveRenewed puts one sign-in in the store. It leaves the lease its timeout: a run
// killed in the middle of a save would otherwise keep the sign-in for good, and the
// lease lasts far longer than the save may take. The end of the run does not cut it
// short: a save given up halfway could still land after the one close makes.
func (s *signInSession) saveRenewed(ctx context.Context, current []byte) error {
	save, cancel := context.WithTimeout(context.WithoutCancel(ctx), signInSaveTime)
	defer cancel()
	if err := s.put(save, current); err != nil {
		return err
	}
	s.saved = current
	return nil
}

func (s *signInSession) put(ctx context.Context, signIn []byte) error {
	return s.lease.put(ctx, io.NewSectionReader(bytes.NewReader(signIn), 0, int64(len(signIn))), "application/json")
}

func openSignIn(ctx context.Context, address string, notice io.Writer) (session *signInSession, err error) {
	home := os.Getenv("CODEX_HOME")
	if home == "" || !filepath.IsAbs(home) {
		return nil, errors.New("a run that signs in needs an absolute CODEX_HOME")
	}
	store, err := newSignInStore(address)
	if err != nil {
		return nil, err
	}
	lease, err := store.acquire(ctx, notice)
	if err != nil {
		store.client.CloseIdleConnections()
		return nil, fmt.Errorf("take the sign-in lease: %w", err)
	}
	session = &signInSession{lease: lease, path: filepath.Join(home, "auth.json"), notice: notice}
	defer func() {
		if err != nil {
			err = errors.Join(err, session.close(ctx))
		}
	}()
	stored, err := store.read(ctx, maxSignIn)
	if err != nil {
		return session, fmt.Errorf("read the sign-in: %w", err)
	}
	if !isSignIn(stored) {
		return session, errors.New("the store holds no ChatGPT sign-in")
	}
	session.original, session.saved = stored, stored
	if stored, err = session.share(ctx, stored, time.Now()); err != nil {
		return session, err
	}
	if err := writeNew(session.path, stored); err != nil {
		return session, fmt.Errorf("restore the sign-in: %w", err)
	}
	if err := writeNew(codexRequirements, []byte(signInRequirements)); err != nil {
		return session, fmt.Errorf("select the sign-in: %w", err)
	}
	return session, nil
}

// share returns what the run gets: the stored sign-in, or a copy without its
// refresh token once the lease is given back.
func (s *signInSession) share(ctx context.Context, stored []byte, now time.Time) ([]byte, error) {
	ends := accessTokenEnds(stored)
	if ends.IsZero() {
		s.fact = "Sign-in: held for the whole run, because its end is not known"
		return stored, nil
	}
	s.fact = "Sign-in: lasts until " + ends.UTC().Format(time.RFC3339) + ", held for the whole run"
	setting := os.Getenv(signInShareVariable)
	if setting == "" {
		return stored, nil
	}
	least, err := time.ParseDuration(setting)
	if err != nil || least <= 0 {
		s.fact += ", because " + signInShareVariable + " is no duration"
		return stored, nil
	}
	if ends.Before(now.Add(least)) {
		return stored, nil
	}
	copied, err := withoutRefreshToken(stored)
	if err != nil {
		return nil, fmt.Errorf("copy the sign-in: %w", err)
	}
	release, cancel := context.WithTimeout(ctx, signInReleaseTime)
	defer cancel()
	if err := s.lease.unlock(release); err != nil {
		return nil, fmt.Errorf("release the sign-in lease: %w", err)
	}
	s.shared = true
	s.fact = "Sign-in: lasts until " + ends.UTC().Format(time.RFC3339) + ", used as a copy that cannot renew it"
	return copied, nil
}

// close saves a sign-in Codex refreshed since the last save, removes it and the
// requirements from the run's files, and releases the lease. A save that fails after the fence
// keeps the lease endless, so no later run restores a refresh token that was
// already spent. If the fence itself fails, the lease lapses with its timeout,
// and a later run restores the stored sign-in: if Codex had refreshed it, that
// run fails at its own refresh, and the plan needs a new login either way.
// Calling it again does nothing.
func (s *signInSession) close(ctx context.Context) (err error) {
	if s == nil || s.closed {
		return nil
	}
	s.closed = true
	defer s.lease.store.client.CloseIdleConnections()
	// Stop the renewals first: one landing after the fence below would give the
	// lease a timeout again.
	var lost error
	if s.stopKeeping != nil {
		s.stopKeeping()
		if err := <-s.kept; err != nil {
			lost = fmt.Errorf("keep the sign-in lease: %w", err)
		}
		<-s.checked
	}
	defer func() {
		if lost != nil {
			err = errors.Join(lost, err)
		}
	}()
	// The run may have ended with a signal; the sign-in is saved all the same.
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), signInSaveTime)
	defer cancel()

	// A sign-in that cannot be read or is no sign-in is not saved. If Codex had
	// refreshed it, the stored one is spent either way, and keeping the lease
	// would not bring the new one back.
	current, readErr := readPrivate(s.path)
	errs := errors.Join(removeFile(s.path), removeFile(codexRequirements))
	if s.shared {
		return errs
	}
	if readErr != nil {
		errs = errors.Join(fmt.Errorf("read the refreshed sign-in: %w", readErr), errs)
	} else if s.saved != nil && current != nil && !bytes.Equal(current, s.saved) {
		if !isSignIn(current) {
			_, _ = fmt.Fprintln(s.notice, "lane-state: the sign-in changed into something that is not a sign-in; the store keeps the one it had")
		} else {
			if _, err := s.lease.refresh(cleanup, "Infinite"); err != nil {
				return errors.Join(fmt.Errorf("fence the sign-in save: %w", err), errs)
			}
			if err := s.put(cleanup, current); err != nil {
				return errors.Join(fmt.Errorf("save the sign-in: %w", err), errs)
			}
		}
	}
	release, cancelRelease := context.WithTimeout(context.WithoutCancel(ctx), signInReleaseTime)
	defer cancelRelease()
	if err := s.lease.unlock(release); err != nil {
		errs = errors.Join(errs, fmt.Errorf("release the sign-in lease: %w", err))
	}
	return errs
}

// isSignIn reports whether data is a Codex sign-in that can refresh itself.
func isSignIn(data []byte) bool {
	var auth struct {
		Tokens *struct {
			RefreshToken string `json:"refresh_token"`
		} `json:"tokens"`
	}
	return json.Unmarshal(data, &auth) == nil && auth.Tokens != nil && auth.Tokens.RefreshToken != ""
}

// accessTokenEnds reads when the access token of a sign-in ends, or returns the
// zero time. Codex reads the same claim to know when to renew.
func accessTokenEnds(data []byte) time.Time {
	var auth struct {
		Tokens struct {
			AccessToken string `json:"access_token"`
		} `json:"tokens"`
	}
	if json.Unmarshal(data, &auth) != nil {
		return time.Time{}
	}
	parts := strings.Split(auth.Tokens.AccessToken, ".")
	if len(parts) != 3 {
		return time.Time{}
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	var claims struct{ Exp int64 }
	if err != nil || json.Unmarshal(payload, &claims) != nil || claims.Exp <= 0 {
		return time.Time{}
	}
	return time.Unix(claims.Exp, 0)
}

// withoutRefreshToken empties the refresh token of a sign-in and keeps the rest.
// Codex does not read a sign-in that lacks the field.
func withoutRefreshToken(data []byte) ([]byte, error) {
	var auth, tokens map[string]json.RawMessage
	if err := json.Unmarshal(data, &auth); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(auth["tokens"], &tokens); err != nil {
		return nil, err
	}
	tokens["refresh_token"] = json.RawMessage(`""`)
	var err error
	if auth["tokens"], err = json.Marshal(tokens); err != nil {
		return nil, err
	}
	return json.Marshal(auth)
}

// writeNew replaces path with a private file holding data. It removes what is
// there first, so it never writes through a link a run's command left there.
func writeNew(path string, data []byte) (err error) {
	if err := removeFile(path); err != nil {
		return err
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	_, err = file.Write(data)
	return err
}

// readPrivate reads a regular file, without following a link, or returns nil
// when there is none. It never waits on a FIFO a run left in its place: the
// open does not block, and the file is checked before it is read.
func readPrivate(path string) ([]byte, error) {
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	if info, err := file.Stat(); err != nil || !info.Mode().IsRegular() {
		return nil, errors.Join(err, errors.New("not a regular file"))
	}
	data, err := io.ReadAll(io.LimitReader(file, maxSignIn+1))
	if err == nil && len(data) > maxSignIn {
		return nil, errors.New("larger than a sign-in")
	}
	return data, err
}

func removeFile(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// secrets are the tokens of the sign-in the run restored and of the one Codex
// left, so a run's record never carries them. Without a sign-in there are none.
func (s *signInSession) secrets() []string {
	if s == nil {
		return nil
	}
	secrets := signInSecrets(s.original)
	if current, err := readPrivate(s.path); err == nil && current != nil {
		secrets = append(secrets, signInSecrets(current)...)
	}
	return secrets
}

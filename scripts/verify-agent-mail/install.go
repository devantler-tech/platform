package main

import (
	"context"
	"crypto/pbkdf2"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
)

var (
	rotationIDPattern  = regexp.MustCompile(`^[a-f0-9]{32}$`)
	fingerprintPattern = regexp.MustCompile(`^[a-f0-9]{64}$`)
	appPasswordPattern = regexp.MustCompile(`^app_[A-Za-z0-9_-]{16,120}$`)
)

type agentPasswordStore struct {
	read   func(context.Context) (credential, error)
	update func(context.Context, string) error
}

// Derive a password verifier for this rotation only. The rotation ID supplies
// the fresh random salt, while the verifier travels in the private handoff.
func predecessorFingerprint(rotation, password string) (string, error) {
	return rotationCredentialFingerprint(rotation, password, "")
}

func rotationCredentialFingerprint(rotation, password, purpose string) (string, error) {
	if !rotationIDPattern.MatchString(rotation) {
		return "", errors.New("invalid rotation")
	}
	salt, err := hex.DecodeString(rotation)
	if err != nil {
		return "", err
	}
	salt = append(salt, purpose...)
	const iterations = 600_000
	proof, err := pbkdf2.Key(sha256.New, password, salt, iterations, sha256.Size)
	if err != nil {
		return "", err
	}
	defer clear(proof)
	return hex.EncodeToString(proof), nil
}

func writePredecessorFingerprint(ctx context.Context, rotation string, out io.Writer, read func(context.Context) (credential, error)) int {
	refuse := func(stage string) int {
		_, _ = fmt.Fprintf(out, "AGENT_MAIL_PREDECESSOR=UNVERIFIED stage=%s\n", stage)
		return 2
	}
	if !rotationIDPattern.MatchString(rotation) {
		return refuse("rotation")
	}
	current, err := read(ctx)
	if err != nil || current.address != agentMailbox {
		return refuse("keychain")
	}
	proof, err := predecessorFingerprint(rotation, current.password)
	if err != nil {
		return refuse("derivation")
	}
	if _, err := fmt.Fprintln(out, proof); err != nil {
		return 2
	}
	return 0
}

// installAgentPassword keeps both Stalwart credentials intact. The protected
// rotation may revoke the predecessor only after it accepts this host receipt.
func installAgentPassword(ctx context.Context, in io.Reader, out io.Writer, store agentPasswordStore, verify func(credential) bool) int {
	refuse := func(stage string) int {
		_, _ = fmt.Fprintf(out, "AGENT_MAIL_INSTALL=UNVERIFIED stage=%s\n", stage)
		return 2
	}

	const inputLimit = 256
	raw, err := io.ReadAll(io.LimitReader(in, inputLimit+1))
	if err != nil || len(raw) > inputLimit {
		return refuse("handoff")
	}
	defer clear(raw)
	fields := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
	if len(fields) != 3 || !rotationIDPattern.MatchString(fields[0]) ||
		!fingerprintPattern.MatchString(fields[1]) || !appPasswordPattern.MatchString(fields[2]) {
		return refuse("handoff")
	}
	current, err := store.read(ctx)
	if err != nil || current.address != agentMailbox {
		return refuse("keychain")
	}
	next := credential{address: agentMailbox, password: fields[2]}
	if current != next {
		fingerprint, err := predecessorFingerprint(fields[0], current.password)
		if err != nil || subtle.ConstantTimeCompare([]byte(fingerprint), []byte(fields[1])) != 1 {
			return refuse("stale-handoff")
		}
	}
	if !verify(next) {
		return refuse("submission")
	}
	if current != next {
		// Network verification can take several seconds. Refuse to replace an
		// item that changed while the replacement was being tested.
		latest, err := store.read(ctx)
		if err != nil || latest != current {
			return refuse("keychain-changed")
		}
		if err := store.update(ctx, next.password); err != nil {
			return refuse("keychain-write")
		}
	}
	readback, err := store.read(ctx)
	if err != nil || readback != next {
		return refuse("keychain-readback")
	}
	if _, err := fmt.Fprintf(out, "AGENT_MAIL_INSTALL=PASS rotation=%s sent=false\n", fields[0]); err != nil {
		return 2
	}
	return 0
}

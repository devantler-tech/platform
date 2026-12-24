package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"os"
)

const (
	privateRecoveryFolder = "/recovery/"
	privateCandidate      = privateRecoveryFolder + "pending.tar"
	privateReceipt        = privateRecoveryFolder + "pending.sha256"
)

// retainPrivateArchive stores one unresolved candidate on the same role-scoped
// volume, outside the runs reader and the canonical archive's write fence.
func (s *stateStore) retainPrivateArchive(ctx context.Context, candidate string, notice io.Writer) (err error) {
	if s.folder != stateFolder {
		return errors.New("private recovery requires the role memory store")
	}
	file, err := os.Open(candidate)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("private recovery requires a regular archive")
	}
	hash := sha256.New()
	if _, err := io.Copy(hash, io.NewSectionReader(file, 0, info.Size())); err != nil {
		return err
	}
	want := hex.EncodeToString(hash.Sum(nil))

	recovery := *s
	recovery.folder, recovery.object, recovery.holds = privateRecoveryFolder, privateCandidate, "the private recovery slot"
	lease, err := recovery.acquire(ctx, notice)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, releaseArchiveLease(ctx, lease)) }()

	receipt := recovery
	receipt.object = privateReceipt
	raw, err := receipt.read(ctx, sha256.Size*2+1)
	if err != nil {
		return err
	}
	actual, err := recovery.candidateDigest(ctx)
	if err != nil {
		return err
	}
	if err := checkRecoverySlot(want, actual, raw); err != nil {
		return err
	}
	if raw != nil {
		// Idempotent after a lost response only when the stored bytes match.
		return nil
	}
	if actual == "" {
		if err := lease.put(ctx, io.NewSectionReader(file, 0, info.Size()), "application/x-tar"); err != nil {
			return err
		}
		actual, err = recovery.candidateDigest(ctx)
		if err != nil {
			return err
		}
		if actual != want {
			return errors.New("private candidate did not survive byte-for-byte readback")
		}
	}
	receiptLease := *lease
	receiptLease.store = &receipt
	body := []byte(want + "\n")
	if err := receiptLease.put(ctx, io.NewSectionReader(bytes.NewReader(body), 0, int64(len(body))), "text/plain"); err != nil {
		return err
	}
	verified, err := receipt.read(ctx, int64(len(body)))
	if err != nil {
		return err
	}
	if !bytes.Equal(verified, body) {
		return errors.New("private candidate completion receipt did not survive readback")
	}
	return nil
}

func checkRecoverySlot(want, actual string, receipt []byte) error {
	if (actual != "" && actual != want) || (receipt != nil && (actual != want || string(receipt) != want+"\n")) {
		return errors.New("the private recovery slot is occupied")
	}
	return nil
}

func (s *stateStore) candidateDigest(ctx context.Context) (digest string, err error) {
	response, err := s.request(ctx, http.MethodGet, s.object, nil, nil)
	if err != nil {
		return "", err
	}
	if response.StatusCode == http.StatusNotFound {
		return "", closeResponse(response, http.StatusNotFound)
	}
	if response.StatusCode != http.StatusOK {
		return "", closeResponse(response, http.StatusOK)
	}
	defer func() { err = errors.Join(err, response.Body.Close()) }()
	hash := sha256.New()
	if _, err := io.Copy(hash, response.Body); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

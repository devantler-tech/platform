package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"maps"
	"math"
	"os"
	"path/filepath"

	"filippo.io/age"
)

const (
	agentRotationSealedReceipt   = "agent-rotation-receipt.age.json"
	agentRotationCheckpointLimit = 65536
)

func agentRotationCheckpointName(rotation string) string {
	return ".agent-mail-rotation-" + rotation + ".json"
}

type agentRotationApproval struct {
	Rotation          string `json:"rotation"`
	Address           string `json:"address"`
	Account           string `json:"account"`
	Predecessor       string `json:"predecessor"`
	CurrentVersion    uint64 `json:"currentVersion"`
	RecoveryRecipient string `json:"recoveryRecipient"`
}

type agentRotationCheckpoint struct {
	agentRotationApproval
	Before      map[string]string `json:"before"`
	Replacement string            `json:"replacement,omitempty"`
	Receipt     []byte            `json:"receipt,omitempty"`
}

func decodeAgentRotationFile(raw []byte, target any) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(target) != nil || decoder.Decode(new(any)) != io.EOF {
		return errConfiguration
	}
	return nil
}

func (m management) stageRecoverableAgentRotation(ctx context.Context, inputDir, outputDir, dataDir, address, account string) error {
	if !privateAgentRotationDirectory(outputDir) {
		return errConfiguration
	}
	raw, err := privateInput(inputDir, agentRotationRequestFile, 4096)
	request := agentRotationApproval{CurrentVersion: math.MaxUint64}
	if err != nil || decodeAgentRotationFile(raw, &request) != nil {
		return errConfiguration
	}
	return m.enrollRecoverableAgentRotation(ctx, outputDir, dataDir, address, account, request)
}

// The protected caller has verified that this rotation has no OpenBao pending
// record and that the approved current version is still active. The bootstrap
// holds the mail-store lock. Keep the intent before issuance and seal the
// one-time response before publishing it so the serving workload can resume
// even if the transfer fails or the worker disappears.
func (m management) enrollRecoverableAgentRotation(ctx context.Context, outputDir, dataDir, address, account string, request agentRotationApproval) error {
	if request.Address != address || request.Account != account || !jmapIDPattern.MatchString(account) ||
		!agentRotationID.MatchString(request.Rotation) || !jmapIDPattern.MatchString(request.Predecessor) ||
		request.CurrentVersion >= (1<<32)-1 || len(request.RecoveryRecipient) != 1959 {
		return errConfiguration
	}
	recipient, err := age.ParseHybridRecipient(request.RecoveryRecipient)
	if err != nil || recipient.String() != request.RecoveryRecipient {
		return errConfiguration
	}

	name := agentRotationCheckpointName(request.Rotation)
	path := filepath.Join(dataDir, name)
	description := agentRotationDescription + request.Rotation
	before, err := m.agentPasswordInventory(ctx, account)
	if err != nil {
		return errConfiguration
	}
	if _, found := before[request.Predecessor]; !found {
		return errConfiguration
	}
	info, err := os.Lstat(path)
	checkpoint := agentRotationCheckpoint{agentRotationApproval: agentRotationApproval{CurrentVersion: math.MaxUint64}}
	switch {
	case os.IsNotExist(err):
		for _, label := range before {
			if label == description {
				return errConfiguration
			}
		}
		checkpoint = agentRotationCheckpoint{agentRotationApproval: request, Before: before}
		if writeAgentRotationCheckpoint(path, checkpoint, false) != nil {
			return errConfiguration
		}
	case err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600:
		return errConfiguration
	default:
		raw, readErr := privateInput(dataDir, name, agentRotationCheckpointLimit)
		if readErr != nil || decodeAgentRotationFile(raw, &checkpoint) != nil || checkpoint.agentRotationApproval != request {
			return errConfiguration
		}
	}

	if checkpoint.Replacement == "" && len(checkpoint.Receipt) == 0 {
		if err := m.reconcileUnsealedAgentRotation(ctx, checkpoint, description, before); err != nil {
			return err
		}
		id, password, err := m.createManagedAppPassword(ctx, account, "agentRotation", description)
		if _, exists := checkpoint.Before[id]; err != nil || exists {
			return errConfiguration
		}
		receipt := agentRotationReceipt{
			Rotation: request.Rotation, Address: address, Account: account,
			Predecessor: request.Predecessor, Replacement: id, Password: password,
		}
		var sealed bytes.Buffer
		writer, err := age.Encrypt(&sealed, recipient)
		if err != nil || json.NewEncoder(writer).Encode(receipt) != nil || writer.Close() != nil {
			return errConfiguration
		}
		checkpoint.Replacement, checkpoint.Receipt = id, sealed.Bytes()
		if writeAgentRotationCheckpoint(path, checkpoint, true) != nil {
			return errConfiguration
		}
		before, err = m.agentPasswordInventory(ctx, account)
		if err != nil {
			return errConfiguration
		}
	}
	if len(checkpoint.Receipt) == 0 || len(checkpoint.Receipt) > 4096 ||
		verifyAgentRotationReplacement(before, checkpoint.Replacement, description) != nil ||
		!matchesAgentRotationInventory(checkpoint.Before, before, checkpoint.Predecessor, checkpoint.Replacement) {
		return errConfiguration
	}
	return writePrivateEnrollment(filepath.Join(outputDir, agentRotationSealedReceipt), checkpoint.Receipt, false, 0600)
}

func writeAgentRotationCheckpoint(path string, checkpoint agentRotationCheckpoint, replace bool) error {
	raw, err := json.Marshal(checkpoint)
	if err != nil || len(raw)+1 > agentRotationCheckpointLimit {
		return errConfiguration
	}
	return writePrivateEnrollment(path, json.RawMessage(raw), replace, 0600)
}

func matchesAgentRotationInventory(expected, actual map[string]string, predecessor, replacement string) bool {
	if _, exists := expected[predecessor]; !exists || predecessor == replacement {
		return false
	}
	if replacement != "" {
		if _, exists := expected[replacement]; exists {
			return false
		}
		actual = maps.Clone(actual)
		delete(actual, replacement)
	}
	return maps.Equal(expected, actual)
}

// A lost creation response may leave exactly one new credential. Only the
// original intent's unsealed replacement can be removed. An unexpected
// inventory, an ambiguous label, or a readback failure stops the retry.
func (m management) reconcileUnsealedAgentRotation(ctx context.Context, checkpoint agentRotationCheckpoint, description string, actual map[string]string) error {
	var orphan string
	for id, label := range actual {
		if label == description {
			if orphan != "" {
				return errConfiguration
			}
			orphan = id
		}
	}
	if !matchesAgentRotationInventory(checkpoint.Before, actual, checkpoint.Predecessor, orphan) {
		return errConfiguration
	}
	if orphan == "" {
		return nil
	}
	result, setErr := m.call(ctx, "AppPassword", "set", map[string]any{
		"accountId": checkpoint.Account, "destroy": []string{orphan},
	})
	if setErr == nil {
		destroyed, ok := result["destroyed"].([]any)
		if result["accountId"] != checkpoint.Account || !ok || len(destroyed) != 1 ||
			destroyed[0] != orphan || result["notDestroyed"] != nil {
			return errConfiguration
		}
	}
	after, err := m.agentPasswordInventory(ctx, checkpoint.Account)
	if err != nil || !maps.Equal(checkpoint.Before, after) {
		return errConfiguration
	}
	return nil
}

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
)

const agentRotationRetirementFile = "agent-rotation-retirement.json"

// The protected caller produces this ticket from the current promoted record
// after verifying its signed host receipt. It carries no app password.
type agentRotationRetirement struct {
	Rotation      string `json:"rotation"`
	Address       string `json:"address"`
	Account       string `json:"account"`
	Predecessor   string `json:"predecessor"`
	Replacement   string `json:"replacement"`
	PriorVersion  uint64 `json:"priorVersion"`
	ActiveVersion uint64 `json:"activeVersion"`
}

func (m management) retireAgentRotation(ctx context.Context, dir, dataDir, address, account string) error {
	if !privateAgentRotationDirectory(dir) {
		return errConfiguration
	}
	raw, err := privateInput(dir, agentRotationRetirementFile, 1024)
	if err != nil {
		return errConfiguration
	}
	// Zero is valid for the first promotion, so a missing version must have
	// a different value.
	ticket := agentRotationRetirement{PriorVersion: math.MaxUint64}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&ticket) != nil || decoder.Decode(new(any)) != io.EOF {
		return errConfiguration
	}
	return m.retireAgentWithCheckpoint(ctx, dataDir, address, account, ticket)
}

func (m management) retireAgentWithCheckpoint(ctx context.Context, dataDir, address, account string, ticket agentRotationRetirement) error {
	if !agentRotationID.MatchString(ticket.Rotation) {
		return errConfiguration
	}
	name := agentRotationCheckpointName(ticket.Rotation)
	path := filepath.Join(dataDir, name)
	info, err := os.Lstat(path)
	// Older credentials can still be retired from their signed custody proof.
	if os.IsNotExist(err) {
		return m.retireAgentPredecessor(ctx, address, account, ticket)
	}
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
		return errConfiguration
	}
	raw, err := privateInput(dataDir, name, agentRotationCheckpointLimit)
	checkpoint := agentRotationCheckpoint{agentRotationApproval: agentRotationApproval{CurrentVersion: math.MaxUint64}}
	if err != nil || decodeAgentRotationFile(raw, &checkpoint) != nil ||
		checkpoint.Rotation != ticket.Rotation || checkpoint.Address != address || checkpoint.Account != account ||
		checkpoint.CurrentVersion != ticket.PriorVersion || checkpoint.Predecessor != ticket.Predecessor ||
		checkpoint.Replacement != ticket.Replacement || len(checkpoint.Receipt) == 0 ||
		m.retireAgentPredecessor(ctx, address, account, ticket) != nil {
		return errConfiguration
	}
	// The promoted OpenBao pair and the native replacement have both been
	// verified. This receipt is now redundant.
	if os.Remove(path) != nil {
		return errConfiguration
	}
	store, err := os.Open(dataDir)
	if err != nil {
		return errConfiguration
	}
	defer func() { _ = store.Close() }()
	if store.Sync() != nil {
		return errConfiguration
	}
	return nil
}

func (m management) retireAgentPredecessor(ctx context.Context, address, account string, ticket agentRotationRetirement) error {
	if ticket.Address != address || ticket.Account != account || !jmapIDPattern.MatchString(account) ||
		!agentRotationID.MatchString(ticket.Rotation) || !jmapIDPattern.MatchString(ticket.Predecessor) ||
		!jmapIDPattern.MatchString(ticket.Replacement) || ticket.Predecessor == ticket.Replacement ||
		ticket.ActiveVersion == 0 || ticket.PriorVersion != ticket.ActiveVersion-1 {
		return errConfiguration
	}
	before, err := m.agentPasswordInventory(ctx, account)
	if err != nil || verifyAgentRotationReplacement(before, ticket.Replacement, agentRotationDescription+ticket.Rotation) != nil {
		return errConfiguration
	}
	if _, present := before[ticket.Predecessor]; !present {
		return nil
	}
	result, setErr := m.call(ctx, "AppPassword", "set", map[string]any{
		"accountId": account, "destroy": []string{ticket.Predecessor},
	})
	if setErr == nil {
		destroyed, ok := result["destroyed"].([]any)
		if result["accountId"] != account || !ok || len(destroyed) != 1 || destroyed[0] != ticket.Predecessor ||
			result["notDestroyed"] != nil {
			return errConfiguration
		}
	}
	// With the recovery process holding the volume lock, the before/after
	// inventory also proves a successful deletion if the reply was lost.
	after, err := m.agentPasswordInventory(ctx, account)
	delete(before, ticket.Predecessor)
	if err != nil || !maps.Equal(before, after) {
		return errConfiguration
	}
	return nil
}

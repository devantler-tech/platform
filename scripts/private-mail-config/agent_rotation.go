package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"syscall"
)

const (
	agentRotationRequestFile = "agent-rotation-request.json"
	agentRotationReceiptFile = "agent-rotation-receipt.json"
	agentRotationDescription = "Managed agent mail rotation "
	tmpfsMagic               = 0x01021994
)

var agentRotationID = regexp.MustCompile(`^[a-f0-9]{32}$`)

type agentRotationRequest struct {
	Rotation    string `json:"rotation"`
	Predecessor string `json:"predecessor,omitempty"`
}

type agentRotationReceipt struct {
	Rotation    string `json:"rotation"`
	Address     string `json:"address"`
	Account     string `json:"account"`
	Predecessor string `json:"predecessor"`
	Replacement string `json:"replacement"`
	Password    string `json:"password"`
}

// stageAgentRotation runs under the volume lock on the private recovery
// listener. Only a separate, verified handoff can retire the predecessor.
func (m management) stageAgentRotation(ctx context.Context, inputDir, stagingDir, address, account string) error {
	if !privateAgentRotationDirectory(stagingDir) {
		return errConfiguration
	}
	raw, err := privateInput(inputDir, agentRotationRequestFile, 1024)
	var request agentRotationRequest
	if err != nil || json.Unmarshal(raw, &request) != nil {
		return errConfiguration
	}
	return m.enrollAgentRotation(ctx, stagingDir, address, account, request)
}

func privateAgentRotationDirectory(dir string) bool {
	var filesystem syscall.Statfs_t
	info, err := os.Lstat(dir)
	return err == nil && info.IsDir() && info.Mode().Perm() == 0700 &&
		syscall.Statfs(dir, &filesystem) == nil && filesystem.Type == tmpfsMagic
}

func (m management) enrollAgentRotation(ctx context.Context, dir, address, account string, request agentRotationRequest) error {
	if !jmapIDPattern.MatchString(account) || !agentRotationID.MatchString(request.Rotation) ||
		request.Predecessor != "" && !jmapIDPattern.MatchString(request.Predecessor) {
		return errConfiguration
	}
	description := agentRotationDescription + request.Rotation
	path := filepath.Join(dir, agentRotationReceiptFile)
	info, err := os.Lstat(path)
	credentials, listErr := m.agentPasswordInventory(ctx, account)
	if listErr != nil {
		return errConfiguration
	}
	if err == nil {
		if !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
			return errConfiguration
		}
		raw, err := privateInput(dir, agentRotationReceiptFile, 4096)
		var receipt agentRotationReceipt
		if err != nil || json.Unmarshal(raw, &receipt) != nil ||
			receipt.Rotation != request.Rotation || receipt.Address != address || receipt.Account != account ||
			request.Predecessor != "" && receipt.Predecessor != request.Predecessor ||
			!managedAppPassword.MatchString(receipt.Password) {
			return errConfiguration
		}
		return validateAgentRotationInventory(credentials, receipt, description)
	}
	if !os.IsNotExist(err) {
		return errConfiguration
	}

	predecessor := request.Predecessor
	if predecessor == "" && len(credentials) == 1 {
		for id := range credentials {
			predecessor = id
		}
	}
	if _, exists := credentials[predecessor]; !exists {
		return errConfiguration
	}
	for _, present := range credentials {
		// A create with a lost one-time response leaves this label behind.
		// Refuse a duplicate instead of replacing any credential.
		if present == description {
			return errConfiguration
		}
	}
	id, password, err := m.createManagedAppPassword(ctx, account, "agentRotation", description)
	_, alreadyExisted := credentials[id]
	if err != nil || alreadyExisted {
		return errConfiguration
	}
	receipt := agentRotationReceipt{
		Rotation: request.Rotation, Address: address, Account: account,
		Predecessor: predecessor, Replacement: id, Password: password,
	}
	// Keep the one-time response before readback so a transient inventory
	// failure can resume the same issuance. The caller requires tmpfs.
	if writePrivateEnrollment(path, receipt, false, 0600) != nil {
		return errConfiguration
	}
	credentials, err = m.agentPasswordInventory(ctx, account)
	if err != nil {
		return errConfiguration
	}
	return validateAgentRotationInventory(credentials, receipt, description)
}

func (m management) agentPasswordInventory(ctx context.Context, account string) (map[string]string, error) {
	const limit = 128
	// Without explicit IDs, Stalwart 1.2.1 includes other credential types
	// in AppPassword/get's notFound. Query the app-password IDs first.
	query, err := m.call(ctx, "AppPassword", "query", map[string]any{
		"accountId": account, "limit": limit, "calculateTotal": true,
	})
	ids, ok := query["ids"].([]any)
	if err != nil || query["accountId"] != account || !ok || len(ids) > limit ||
		query["position"] != float64(0) || query["total"] != float64(len(ids)) {
		return nil, errConfiguration
	}
	expected := make(map[string]bool, len(ids))
	for _, value := range ids {
		id, _ := value.(string)
		if !jmapIDPattern.MatchString(id) || expected[id] {
			return nil, errConfiguration
		}
		expected[id] = true
	}
	credentials := make(map[string]string, len(ids))
	if len(ids) == 0 {
		return credentials, nil
	}
	result, err := m.call(ctx, "AppPassword", "get", map[string]any{
		"accountId": account, "ids": ids, "properties": []string{"id", "description"},
	})
	items, listErr := bookingEnrollmentList(result)
	if err != nil || result["accountId"] != account || listErr != nil || len(items) != len(ids) {
		return nil, errConfiguration
	}
	for _, item := range items {
		fields, _ := item.(map[string]any)
		id, _ := fields["id"].(string)
		description, valid := fields["description"].(string)
		_, duplicate := credentials[id]
		if !expected[id] || !valid || duplicate {
			return nil, errConfiguration
		}
		credentials[id] = description
	}
	return credentials, nil
}

func validateAgentRotationInventory(credentials map[string]string, receipt agentRotationReceipt, description string) error {
	_, predecessorExists := credentials[receipt.Predecessor]
	if !predecessorExists || receipt.Predecessor == receipt.Replacement {
		return errConfiguration
	}
	return verifyAgentRotationReplacement(credentials, receipt.Replacement, description)
}

func verifyAgentRotationReplacement(credentials map[string]string, replacement, description string) error {
	if credentials[replacement] != description {
		return errConfiguration
	}
	for id, present := range credentials {
		if present == description && id != replacement {
			return errConfiguration
		}
	}
	return nil
}

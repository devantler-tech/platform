package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"reflect"
	"time"

	"github.com/devantler-tech/platform/internal/maildrift"
)

const driftWriterLifetime = 2 * time.Hour
const driftWriterDescription = "Platform scheduled mail drift writer"

var driftWriterPermissions = map[string]any{
	"@type": "Replace",
	"permissions": map[string]any{
		"authenticate":          true,
		"sysOAuthClientGet":     true,
		"sysOAuthClientQuery":   true,
		"sysOAuthClientCreate":  true,
		"sysOAuthClientDestroy": true,
	},
}

func (m management) stageDriftWriter(parent context.Context, account, until string, now time.Time) error {
	expiry, err := time.Parse(time.RFC3339, until)
	if !jmapIDPattern.MatchString(account) || err != nil || expiry.UTC().Format(time.RFC3339) != until ||
		!expiry.After(now) || expiry.Sub(now) > driftWriterLifetime {
		return errConfiguration
	}
	dir, err := os.Lstat(maildrift.WriterDir)
	if err != nil || !dir.IsDir() {
		return errConfiguration
	}
	file, err := os.CreateTemp(maildrift.WriterDir, ".writer-")
	if err != nil {
		return errConfiguration
	}
	defer func() { _ = os.Remove(file.Name()) }()
	defer func() { _ = file.Close() }()

	ctx, cancel := context.WithTimeout(parent, 20*time.Second)
	defer cancel()
	records, err := m.driftWriterRecords(ctx, account, nil)
	if err != nil {
		return err
	}
	var prior string
	for _, record := range records {
		if record["description"] != driftWriterDescription {
			continue
		}
		id, _ := record["id"].(string)
		oldUntil, _ := record["expiresAt"].(string)
		oldExpiry, err := time.Parse(time.RFC3339, oldUntil)
		if prior != "" || !jmapIDPattern.MatchString(id) || err != nil ||
			oldExpiry.UTC().Format(time.RFC3339) != oldUntil || oldExpiry.Sub(now) > driftWriterLifetime ||
			!matchesDriftWriter(record, id, oldUntil) {
			return errConfiguration
		}
		prior = id
	}
	// Expired keys still count against Stalwart's quota. Only replace the managed writer.
	if prior != "" && m.removeDriftWriter(ctx, account, prior) != nil {
		return errConfiguration
	}
	minted, err := m.call(ctx, "ApiKey", "set", map[string]any{
		"accountId": account,
		"create": map[string]any{
			"writer": map[string]any{
				"description": driftWriterDescription, "expiresAt": until, "permissions": driftWriterPermissions,
				"allowedIps": map[string]bool{"127.0.0.1/32": true},
			},
		},
	})
	if err != nil || minted["accountId"] != account {
		return errConfiguration
	}
	created, _ := minted["created"].(map[string]any)
	credential, _ := created["writer"].(map[string]any)
	id, _ := credential["id"].(string)
	if len(created) != 1 || !jmapIDPattern.MatchString(id) || minted["notCreated"] != nil {
		return errConfiguration
	}
	staged := false
	defer func() {
		if !staged {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			_ = m.removeDriftWriter(cleanup, account, id)
		}
	}()
	raw, _ := credential["secret"].(string)
	key := []byte(raw)
	defer clear(key)
	if !maildrift.ValidWriterKey(key) {
		return errConfiguration
	}
	records, err = m.driftWriterRecords(ctx, account, []string{id})
	if err != nil || len(records) != 1 || !matchesDriftWriter(records[0], id, until) {
		return errConfiguration
	}
	if _, err := fmt.Fprintf(file, "header = \"Authorization: Bearer %s\"\n", key); err != nil {
		return errConfiguration
	}
	if file.Close() != nil || os.Rename(file.Name(), maildrift.WriterConfig) != nil {
		return errConfiguration
	}
	staged = true
	return nil
}

func (m management) driftWriterRecords(ctx context.Context, account string, ids []string) ([]map[string]any, error) {
	args := map[string]any{"accountId": account,
		"properties": []string{"id", "description", "expiresAt", "allowedIps", "permissions"}}
	if ids != nil {
		args["ids"] = ids
	}
	result, err := m.call(ctx, "ApiKey", "get", args)
	if err != nil || result["accountId"] != account {
		return nil, errConfiguration
	}
	list, listOK := result["list"].([]any)
	missing, missingOK := result["notFound"].([]any)
	if !listOK || !missingOK || ids != nil && len(missing) != 0 {
		return nil, errConfiguration
	}
	records := make([]map[string]any, 0, len(list))
	for _, item := range list {
		record, ok := item.(map[string]any)
		if !ok {
			return nil, errConfiguration
		}
		records = append(records, record)
	}
	return records, nil
}

func matchesDriftWriter(record map[string]any, id, until string) bool {
	ip, ok := record["allowedIps"].(map[string]any)
	return record["id"] == id && record["description"] == driftWriterDescription && record["expiresAt"] == until &&
		reflect.DeepEqual(record["permissions"], driftWriterPermissions) &&
		ok && len(ip) == 1 && (ip["127.0.0.1"] == true || ip["127.0.0.1/32"] == true)
}

func (m management) removeDriftWriter(ctx context.Context, account, id string) error {
	result, err := m.call(ctx, "ApiKey", "set", map[string]any{"accountId": account, "destroy": []string{id}})
	if err != nil || result["accountId"] != account ||
		!reflect.DeepEqual(result["destroyed"], []any{id}) || result["notDestroyed"] != nil {
		return errors.New("exercise writer revocation could not be verified")
	}
	return nil
}

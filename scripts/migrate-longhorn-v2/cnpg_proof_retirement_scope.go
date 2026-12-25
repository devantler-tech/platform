package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
)

var errCNPGProofRetirementScope = errors.New("the isolated archive proof is outside the reviewed retirement scope")

type cnpgProofRetirementScope struct {
	journal object
	record  cnpgProofRecord
	digest  string
}

func readCNPGProofRetirementScope(ctx context.Context, c client, target, currentRun string) (cnpgProofRetirementScope, error) {
	var scope cnpgProofRetirementScope
	journal, record, err := readCNPGProof(ctx, c, target)
	if err != nil {
		return scope, err
	}
	if !recoveredNativeObject(journal, "v1", "ConfigMap", "longhorn-system") ||
		record.Phase != cnpgArchiveCredentialRetired || record.Cleaned || validateCNPGRestoreReceipt(record) != nil {
		return scope, errCNPGProofRetirementScope
	}
	run, source := record.Run, record.Source
	if record.Executor != nil {
		previous, err := readFinishedMigrationRunAttempt(ctx, c, run, source, true)
		if err != nil || previous.Attempt != 1 || previous.Path != ".github/workflows/prepare-longhorn-v2-node.yaml" {
			return scope, errCNPGProofRetirementScope
		}
		run, source = record.Executor.Run, record.Executor.Source
	}
	producer, err := readFinishedMigrationRunAttempt(ctx, c, run, source, true)
	if err != nil || producer.Attempt != 1 || producer.Conclusion != "success" ||
		producer.Path != ".github/workflows/prepare-longhorn-v2-node.yaml" || run == currentRun {
		return scope, errCNPGProofRetirementScope
	}
	if err := readCNPGProofRetirementArchive(ctx, c, record); err != nil {
		return scope, err
	}
	ns := record.Resources["Namespace"].Name
	credential, err := c.kubectl(ctx, nil, "get", "secret", "archive-read", "--ignore-not-found", "--output=name", "--namespace="+ns)
	if err != nil || strings.TrimSpace(string(credential)) != "" {
		return scope, errCNPGProofRetirementScope
	}
	body := text(journal, "data", "record")
	hash := sha256.Sum256([]byte(text(journal, "metadata", "uid") + "\n" + body))
	return cnpgProofRetirementScope{journal: journal, record: record, digest: hex.EncodeToString(hash[:])}, nil
}

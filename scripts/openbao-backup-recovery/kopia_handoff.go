package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"path/filepath"

	"github.com/devantler-tech/platform/internal/strictjson"
)

const kopiaRepositoryPath = "infrastructure/velero/repository"

func kopiaPasswordFromRecord(raw []byte) ([]byte, error) {
	var envelope struct {
		Data struct {
			Data struct {
				Password string `json:"password"`
			} `json:"data"`
			Metadata struct {
				Version   int64   `json:"version"`
				Deleted   *string `json:"deletion_time"`
				Destroyed *bool   `json:"destroyed"`
			} `json:"metadata"`
		} `json:"data"`
	}
	names := map[string][]string{
		"": {"data"}, "data": {"data", "metadata"}, "data.data": {"password"},
		"data.metadata": {"version", "deletion_time", "destroyed"},
	}
	if strictjson.Validate(raw, names) != nil || json.Unmarshal(raw, &envelope) != nil {
		return nil, errEvidence
	}
	metadata := envelope.Data.Metadata
	password := []byte(envelope.Data.Data.Password)
	if metadata.Version < 1 || metadata.Deleted == nil || *metadata.Deleted != "" || metadata.Destroyed == nil || *metadata.Destroyed ||
		len(password) == 0 || len(password) > 4096 || bytes.ContainsAny(password, "\x00\r\n") {
		clear(password)
		return nil, errEvidence
	}
	return password, nil
}

func (a *baoAPI) recoverKopiaPassword(ctx context.Context, temporaryRoot, proofDir, archive, output string) error {
	digest, err := privateInput(filepath.Join(proofDir, "snapshot.sha256"), 64)
	if err != nil || len(digest) != 64 {
		return stageError("snapshot")
	}
	snapshot, err := privateInput(archive, maxSnapshotBytes)
	if err != nil {
		return stageError("snapshot")
	}
	defer clear(snapshot)
	actual := sha256.Sum256(snapshot)
	if hex.EncodeToString(actual[:]) != string(digest) {
		return stageError("snapshot")
	}
	if temporaryRoot == "" {
		temporaryRoot, _, err = a.initialize(ctx)
		if err != nil {
			return stageError("initialization")
		}
	}
	var password []byte
	defer func() { clear(password) }()
	err = a.restoreWithReadback(ctx, temporaryRoot, proofDir, snapshot, func(ctx context.Context, root string) error {
		status, raw, requestErr := a.request(ctx, http.MethodGet, "/v1/secret/data/"+kopiaRepositoryPath, root, nil, 1<<20)
		defer clear(raw)
		if requestErr != nil || status != http.StatusOK {
			return errEvidence
		}
		readback, err := kopiaPasswordFromRecord(raw)
		if err != nil {
			return err
		}
		if password == nil {
			password = readback
			return nil
		}
		defer clear(readback)
		if !bytes.Equal(password, readback) {
			return stageError("records")
		}
		return nil
	})
	if err != nil {
		return err
	}
	if writePrivate(output, password) != nil {
		return stageError("private-handoff")
	}
	return nil
}

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"time"
)

const backupIDLayout = "20060102T150405"

type archiveBackup struct {
	ID         string `json:"backup_id"`
	Status     string `json:"status"`
	FinishedAt string `json:"end_time_iso"`
}

type archiveChoice struct {
	Server    string    `json:"server"`
	Backup    string    `json:"backup"`
	Completed time.Time `json:"completed"`
}

var errNoEligibleBackup = errors.New("no Umami backup completed before this rebuild")

// Select from the native archive catalogue, which survives the loss of
// Kubernetes Backup resources. Only backups completed before this rebuild may
// supply recovery data. A backup completed at the cutoff is ineligible.
func newestBackup(catalogue io.Reader, cutoff time.Time) (archiveChoice, error) {
	var listing struct {
		Backups []archiveBackup `json:"backups_list"`
	}
	decoder := json.NewDecoder(catalogue)
	if decoder.Decode(&listing) != nil || !errors.Is(decoder.Decode(new(json.RawMessage)), io.EOF) {
		return archiveChoice{}, errors.New("cannot read one Barman backup catalogue")
	}
	var newest archiveChoice
	seen := make(map[string]bool)
	for _, backup := range listing.Backups {
		if backup.Status != "DONE" {
			continue
		}
		start, startErr := time.Parse(backupIDLayout, backup.ID)
		end, endErr := time.Parse(time.RFC3339Nano, backup.FinishedAt)
		if startErr != nil || start.Format(backupIDLayout) != backup.ID || endErr != nil || end.Before(start) || seen[backup.ID] {
			return archiveChoice{}, errors.New("completed Barman backups do not have unique and valid recovery coordinates")
		}
		seen[backup.ID] = true
		if end.Before(cutoff) && (end.After(newest.Completed) || end.Equal(newest.Completed) && backup.ID > newest.Backup) {
			newest = archiveChoice{Backup: backup.ID, Completed: end}
		}
	}
	if newest.Backup == "" {
		return archiveChoice{}, errNoEligibleBackup
	}
	return newest, nil
}

func selectArchive(input io.Reader, cutoff time.Time) (archiveChoice, error) {
	var archives []struct {
		Server    string          `json:"server"`
		Catalogue json.RawMessage `json:"catalogue"`
	}
	decoder := json.NewDecoder(input)
	if decoder.Decode(&archives) != nil || !errors.Is(decoder.Decode(new(json.RawMessage)), io.EOF) || len(archives) == 0 {
		return archiveChoice{}, errors.New("cannot read the set of Umami archive catalogues")
	}
	var best archiveChoice
	ambiguous := false
	seen := make(map[string]bool)
	for _, entry := range archives {
		if !serverName.MatchString(entry.Server) || seen[entry.Server] {
			return archiveChoice{}, errors.New("the Umami archive server names must be distinct and valid")
		}
		seen[entry.Server] = true
		candidate, err := newestBackup(bytes.NewReader(entry.Catalogue), cutoff)
		if errors.Is(err, errNoEligibleBackup) {
			continue
		}
		if err != nil {
			return archiveChoice{}, err
		}
		candidate.Server = entry.Server
		if candidate.Completed.After(best.Completed) {
			best = candidate
			ambiguous = false
		} else if candidate.Completed.Equal(best.Completed) {
			ambiguous = true
		}
	}
	if ambiguous {
		return archiveChoice{}, errors.New("two Umami archive servers have the same latest completion time")
	}
	if best.Backup == "" {
		return archiveChoice{}, errNoEligibleBackup
	}
	return best, nil
}

func run(args []string, input io.Reader, output io.Writer) error {
	if len(args) < 2 {
		return errors.New("usage: restore-umami-rebuild <source|archives|catalogue|cluster|wal> <RFC3339 cutoff> [run identity, archive server, image, backup ID or WAL]")
	}
	// All operations use two or five arguments. Keep the optional positions
	// addressable without indexing past the end of the shorter form.
	var positions [5]string
	copy(positions[:], args)
	operation, cutoffArg, runID, server, operand := positions[0], positions[1], positions[2], positions[3], positions[4]
	cutoff, err := time.Parse(time.RFC3339, cutoffArg)
	if err != nil {
		return errors.New("invalid recovery cutoff")
	}
	if operation == "source" && len(args) == 2 {
		archive, err := selectArchive(input, cutoff)
		if err != nil {
			return err
		}
		return json.NewEncoder(output).Encode(archive)
	}
	discover := operation == "archives" && len(args) == 2
	if !discover && (len(args) != 5 || !serverName.MatchString(server) || (operation != "catalogue" && operation != "cluster" && operation != "wal")) {
		return errors.New("invalid Umami recovery operation")
	}
	var observed observation
	decoder := json.NewDecoder(input)
	if decoder.Decode(&observed) != nil || !errors.Is(decoder.Decode(new(json.RawMessage)), io.EOF) {
		return errors.New("cannot read one Umami database and archive observation")
	}
	source, err := bindArchive(observed, cutoff)
	if err != nil {
		return err
	}
	if discover || operation == "wal" {
		if !discover && (!runIdentity.MatchString(runID) || server != "umami-db-dr-"+runID || server != source.server) {
			return errors.New("WAL verification requires this rebuild's Umami archive")
		}
		client, closeArchive, err := connectArchive(source)
		if err != nil {
			return err
		}
		defer closeArchive()
		ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer cancel()
		if !discover {
			return verifyArchivedWAL(ctx, source, operand, client.ListObjectsV2)
		}
		servers, err := archiveServers(ctx, source.path, client.ListObjectsV2)
		if err != nil {
			return err
		}
		return json.NewEncoder(output).Encode(servers)
	}
	source.server = server
	var manifest object
	if operation == "catalogue" {
		manifest, err = catalogueJob(runID, operand, source)
	} else {
		manifest, err = recoveredCluster(runID, operand, cutoff, source)
	}
	if err != nil {
		return err
	}
	return json.NewEncoder(output).Encode(manifest)
}

func main() {
	if err := run(os.Args[1:], os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

package main

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
)

const observeKubescapeReplayOperation = "observe-kubescape-offsite-replay"

type kubescapeReplayDispatch struct {
	WitnessRun, Publisher, Index string
}

func authorizeKubescapeReplayDispatch(getenv func(string) string) (kubescapeReplayDispatch, error) {
	var zero kubescapeReplayDispatch
	fields := strings.Split(getenv("LONGHORN_KUBESCAPE_REPLAY_BINDING"), ":")
	if len(fields) != 4 || !validCanonicalRunID(fields[0]) || fields[0] == getenv("GITHUB_RUN_ID") ||
		!benchmarkSourcePattern.MatchString(fields[1]) || fields[2] != "sha256" || !retentionDigest.MatchString(fields[3]) ||
		!validCanonicalRunID(getenv("GITHUB_RUN_ID")) || getenv("LONGHORN_V2_NODE") != "" || getenv("LONGHORN_V2_DATABASE") != "" {
		return zero, errKubescapeReplayPreflight
	}
	switch getenv("LONGHORN_V2_OPERATION") {
	case observeKubescapeReplayOperation:
		if err := authorizeWorkflow(getenv, observeKubescapeReplayOperation); err != nil {
			return zero, err
		}
	case kubescapeReplayRestoreOperation:
		digest, _ := strings.CutPrefix(getenv("LONGHORN_V2_CONFIRM"), kubescapeReplayRestoreOperation+":")
		r := kubescapeReplayRequest{Run: getenv("GITHUB_RUN_ID"), Source: getenv("GITHUB_SHA"), Confirmation: digest}
		if err := authorizeKubescapeReplay(getenv, r); err != nil {
			return zero, err
		}
	default:
		return zero, errKubescapeReplayPreflight
	}
	return kubescapeReplayDispatch{WitnessRun: fields[0], Publisher: fields[1], Index: fields[2] + ":" + fields[3]}, nil
}

func dispatchKubescapeReplay(ctx context.Context, getenv func(string) string, pools map[string]migrationPool) error {
	selected, err := authorizeKubescapeReplayDispatch(getenv)
	if err != nil {
		return err
	}
	source, run := getenv("GITHUB_SHA"), getenv("GITHUB_RUN_ID")
	reader := client{context: "admin@prod", run: kubescapeReplayReadCommand}
	if sourceCurrent(ctx, reader.run, source) != nil {
		return errKubescapeReplayPreflight
	}
	digest := getenv("LONGHORN_KUBESCAPE_PLATFORM_DIGEST")
	if err := reader.verifyStorageMigrationRelease(ctx, digest); err != nil {
		return err
	}
	pair, err := reader.readKubescapeWitnessPair(ctx, selected.WitnessRun)
	if err != nil {
		return err
	}
	if err := reader.verifyKubescapeReplayArchive(ctx, pair.After.Archive); err != nil {
		return err
	}
	verifier, err := resolveKubescapeVerifier(ctx, execute, &http.Client{Timeout: 25 * time.Second}, source, selected.Publisher, selected.Index)
	if err != nil {
		return err
	}
	req := kubescapeReplayRequest{
		Run: run, Source: source, PlatformDigest: digest, Verifier: verifier,
		BeforeID: pair.BeforeID, AfterID: pair.AfterID, Before: pair.Before.Capture, After: pair.After.Capture,
	}
	confirmation, err := req.verifiedConfirmation(pair.After.Archive)
	if err != nil || sourceCurrent(ctx, reader.run, source) != nil {
		return errKubescapeReplayPreflight
	}
	if getenv("LONGHORN_V2_OPERATION") == observeKubescapeReplayOperation {
		fmt.Printf("KUBESCAPE_ARCHIVE_REPLAY=OBSERVED confirmation=%s:%s writes=0\n", kubescapeReplayRestoreOperation, confirmation)
		return nil
	}
	req.Confirmation = confirmation
	if err := authorizeKubescapeReplay(getenv, req); err != nil {
		return err
	}
	c := client{context: "admin@prod", run: execute, inventoryPools: pools}
	journal, err := runKubescapeReplay(ctx, c, req)
	if err != nil {
		return err
	}
	if journal.Record.Retirement != kubescapeReplayRetired {
		return errKubescapeReplayJournal
	}
	fmt.Println("KUBESCAPE_ARCHIVE_REPLAY=VERIFIED engine=v2 scratch=RETIRED servingVolume=RETAINED")
	return nil
}

func kubescapeReplayReadCommand(ctx context.Context, input []byte, program string, args ...string) ([]byte, error) {
	if input != nil || !kubescapeReplayReadAllowed(program, args...) || !commandContextActive(ctx) {
		return nil, errKubescapeReplayPreflight
	}
	return inventoryExecuteCommand(ctx, program, args...)
}

func kubescapeReplayReadAllowed(program string, args ...string) bool {
	if kubescapeWitnessReadAllowed("admin@prod", program, args...) {
		return true
	}
	if program != "kubectl" || len(args) < 6 ||
		!slices.Equal(args[:3], []string{"--context=admin@prod", "--request-timeout=20s", "get"}) {
		return false
	}
	name, tail := args[4], args[5:]
	switch args[3] {
	case "backuprepositories.velero.io", "backups.velero.io", "podvolumebackups.velero.io":
		return len(name) <= 253 && kubeName.MatchString(name) && slices.Equal(tail, []string{"--output=json", "--namespace=velero"})
	case "configmap":
		run, exact := strings.CutPrefix(name, kubescapeReplayJournalPrefix)
		return exact && validCanonicalRunID(run) && slices.Equal(tail, []string{"--output=json", "--namespace=" + kubescapeReplayJournalNamespace})
	case fleetDMFluxSourceKind:
		return name == fleetDMFluxNamespace && slices.Equal(tail, []string{"--output=json", "--namespace=" + fleetDMFluxNamespace})
	case fleetDMFluxRootKind:
		return slices.Contains([]string{"flux-system", "bootstrap", "infrastructure-controllers", "infrastructure", "apps"}, name) &&
			slices.Equal(tail, []string{"--output=json", "--namespace=" + fleetDMFluxNamespace})
	case "providers.pkg.crossplane.io":
		return slices.Contains(platformStorageProviders, name) && slices.Equal(tail, []string{"--output=json"})
	case "clusters.postgresql.cnpg.io":
		for _, database := range platformStorageDatabases {
			if database.Name == name && slices.Equal(tail, []string{"--output=json", "--namespace=" + database.Namespace}) {
				return true
			}
		}
	}
	return false
}

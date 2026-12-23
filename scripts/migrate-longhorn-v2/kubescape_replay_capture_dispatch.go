package main

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
)

const recordKubescapeWitnessOperation = "record-kubescape-replay-witness"

func authorizeKubescapeWitnessCapture(getenv func(string) string) (string, error) {
	raw := getenv("LONGHORN_V2_CONFIRM")
	if getenv("LONGHORN_V2_OPERATION") != recordKubescapeWitnessOperation || getenv("LONGHORN_V2_NODE") != "" ||
		getenv("LONGHORN_V2_DATABASE") != "" || !validCanonicalRunID(getenv("GITHUB_RUN_ID")) {
		return "", errKubescapeArchiveWitness
	}
	if err := authorizeWorkflow(getenv, raw); err != nil {
		return "", err
	}
	if raw == recordKubescapeWitnessOperation+":before" {
		return "", nil
	}
	run, exact := strings.CutPrefix(raw, recordKubescapeWitnessOperation+":after:")
	if !exact || !validCanonicalRunID(run) || run == getenv("GITHUB_RUN_ID") {
		return "", errKubescapeArchiveWitness
	}
	return run, nil
}

func dispatchKubescapeWitnessCapture(ctx context.Context, getenv func(string) string) error {
	priorRun, err := authorizeKubescapeWitnessCapture(getenv)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	reader := client{context: "admin@prod", run: kubescapeWitnessReadCommand}
	source, run := getenv("GITHUB_SHA"), getenv("GITHUB_RUN_ID")
	var prior kubescapeWitnessReceipt
	var priorID benchmarkResource
	var names []string
	if priorRun != "" {
		prior, priorID, err = reader.readKubescapeWitnessReceipt(ctx, priorRun)
		if err != nil || prior.Before != nil {
			return errKubescapeArchiveWitness
		}
		names = slices.Sorted(maps.Keys(prior.Capture.Records))
	}
	observation, err := observeKubescapeReplayWitness(ctx, reader, source, names)
	if err != nil {
		return err
	}
	r := kubescapeWitnessReceipt{Run: run, Source: source, kubescapeWitnessObservation: observation}
	if priorRun != "" {
		if _, err := bindKubescapeArchiveWitness(r.Archive, prior.Capture, r.Capture); err != nil {
			return err
		}
		checked, checkedID, err := reader.readKubescapeWitnessReceipt(ctx, priorRun)
		if err != nil || checkedID != priorID || !recoveryJSONEqual(checked, prior) {
			return errKubescapeArchiveWitness
		}
		r.Before = &priorID
	}
	writer := client{context: "admin@prod", run: execute}
	if err := writer.recordKubescapeWitness(ctx, r); err != nil {
		return err
	}
	phase := "before"
	if r.Before != nil {
		phase = "after"
	}
	fmt.Printf("KUBESCAPE_ARCHIVE_WITNESS=RECORDED phase=%s run=%s\n", phase, r.Run)
	return nil
}

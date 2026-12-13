package main

import (
	"context"
	"errors"
	"fmt"
)

func runCorootPrometheusReplay(ctx context.Context, c client, run, source, digest, confirmation string) (string, error) {
	if err := c.verifyStorageMigrationRelease(ctx, digest); err != nil {
		return "", err
	}
	plan, err := prepareCorootPrometheusReplay(ctx, c, run, source, confirmation)
	if err != nil {
		return "", fmt.Errorf("qualify the isolated Prometheus replay: %w", err)
	}
	if err := c.verifyStorageMigrationRelease(ctx, digest); err != nil {
		return "", err
	}
	journal, err := openCorootPrometheusReplayAttempt(ctx, c, run, source, confirmation, plan)
	if err != nil {
		return "", fmt.Errorf("record the isolated Prometheus replay: %w", err)
	}
	if err := journal.installCorootPrometheusReplay(ctx, c, plan); err != nil {
		return "", fmt.Errorf("isolate the Prometheus replay storage: %w", err)
	}
	data, err := journal.restoreCorootPrometheusArchive(ctx, c, plan)
	if err != nil {
		return "", fmt.Errorf("restore and read the archived Prometheus data: %w", err)
	}
	if err := c.verifyStorageMigrationRelease(ctx, digest); err != nil {
		return "", err
	}
	receipt, err := finishCorootPrometheusReplay(ctx, c, journal, plan, data)
	if err != nil || c.verifyStorageMigrationRelease(ctx, digest) != nil {
		return "", errors.Join(err, errCorootPrometheusOffsiteArchive)
	}
	return receipt, nil
}

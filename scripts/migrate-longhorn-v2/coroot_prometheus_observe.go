package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

const observeCorootPrometheusOperation = "observe-coroot-v2-prometheus"

func authorizeCorootPrometheusObservation(getenv func(string) string) error {
	if getenv("LONGHORN_V2_OPERATION") != observeCorootPrometheusOperation ||
		getenv("LONGHORN_V2_NODE") != "" || getenv("LONGHORN_V2_DATABASE") != "" {
		return errCorootPrometheusSource
	}
	return authorizeWorkflow(getenv, observeCorootPrometheusOperation)
}

func observeCorootPrometheus(ctx context.Context, c client, source string, now time.Time) (at int64, confirmation string, err error) {
	if c.context != "admin@prod" || !commandContextActive(ctx) {
		return 0, "", errCorootPrometheusSource
	}
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	if err := sourceCurrent(ctx, c.run, source); err != nil {
		return 0, "", err
	}
	before, err := readCorootPrometheusSource(ctx, c)
	if err != nil {
		return 0, "", err
	}
	history, err := readCorootPrometheusHistory(ctx, before.Pod, now.Add(-2*time.Minute).Unix())
	if err != nil {
		return 0, "", err
	}
	after, err := readCorootPrometheusSource(ctx, c)
	if err != nil || after != before || ctx.Err() != nil {
		return 0, "", errors.Join(err, errCorootPrometheusSource)
	}
	if err := sourceCurrent(ctx, c.run, source); err != nil {
		return 0, "", err
	}
	scope, err := json.Marshal(struct {
		Version int
		Storage corootPrometheusSource
		History corootPrometheusHistory
	}{1, before, history})
	if err != nil {
		return 0, "", err
	}
	return history.Time, fmt.Sprintf("%x", sha256.Sum256(scope)), nil
}

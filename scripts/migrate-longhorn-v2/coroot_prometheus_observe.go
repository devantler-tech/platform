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

func observeCorootPrometheus(ctx context.Context, c client, source string, now time.Time) (corootPrometheusHistory, string, error) {
	var none corootPrometheusHistory
	if c.context != "admin@prod" || !commandContextActive(ctx) {
		return none, "", errCorootPrometheusSource
	}
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	if err := sourceCurrent(ctx, c.run, source); err != nil {
		return none, "", err
	}
	before, err := readCorootPrometheusSource(ctx, c)
	if err != nil {
		return none, "", err
	}
	history, err := readCorootPrometheusHistory(ctx, before.Pod, now.Add(-2*time.Minute).Unix())
	if err != nil {
		return none, "", err
	}
	after, err := readCorootPrometheusSource(ctx, c)
	if err != nil || after != before || ctx.Err() != nil {
		return none, "", errors.Join(err, errCorootPrometheusSource)
	}
	if err := sourceCurrent(ctx, c.run, source); err != nil {
		return none, "", err
	}
	scope, err := json.Marshal(struct {
		Version int
		Storage corootPrometheusSource
		History corootPrometheusHistory
	}{2, before, history})
	if err != nil {
		return none, "", err
	}
	return history, fmt.Sprintf("%x", sha256.Sum256(scope)), nil
}

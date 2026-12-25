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
	_, history, confirmation, err := bindCorootPrometheusObservation(ctx, c, source, now.Add(-2*time.Minute).Unix())
	return history, confirmation, err
}

func bindCorootPrometheusObservation(ctx context.Context, c client, source string, at int64) (corootPrometheusSource, corootPrometheusHistory, string, error) {
	var noSource corootPrometheusSource
	var none corootPrometheusHistory
	if c.context != "admin@prod" || !commandContextActive(ctx) || !validCorootPrometheusHistoryTime(at) {
		return noSource, none, "", errCorootPrometheusSource
	}
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	if err := sourceCurrent(ctx, c.run, source); err != nil {
		return noSource, none, "", err
	}
	before, err := readCorootPrometheusSource(ctx, c)
	if err != nil {
		return noSource, none, "", err
	}
	history, err := readCorootPrometheusHistory(ctx, before.Pod, at)
	if err != nil {
		return noSource, none, "", err
	}
	after, err := readCorootPrometheusSource(ctx, c)
	if err != nil || after != before || ctx.Err() != nil {
		return noSource, none, "", errors.Join(err, errCorootPrometheusSource)
	}
	if err := sourceCurrent(ctx, c.run, source); err != nil {
		return noSource, none, "", err
	}
	scope, err := json.Marshal(struct {
		Version int
		Storage corootPrometheusSource
		History corootPrometheusHistory
	}{2, before, history})
	if err != nil {
		return noSource, none, "", err
	}
	return before, history, fmt.Sprintf("%x", sha256.Sum256(scope)), nil
}

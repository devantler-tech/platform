package main

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"
)

const observeCorootPrometheusReplayOperation = "observe-coroot-prometheus-offsite-replay"
const corootPrometheusReplayOperation = "replay-coroot-prometheus-offsite"

func authorizeCorootPrometheusReplayObservation(getenv func(string) string) error {
	if getenv("LONGHORN_V2_OPERATION") != observeCorootPrometheusReplayOperation ||
		getenv("LONGHORN_V2_NODE") != "" || getenv("LONGHORN_V2_DATABASE") != "" {
		return errCorootPrometheusOffsiteArchive
	}
	return authorizeWorkflow(getenv, observeCorootPrometheusReplayOperation)
}

func authorizeCorootPrometheusReplay(getenv func(string) string) (string, error) {
	raw := getenv("LONGHORN_V2_CONFIRM")
	digest, exact := strings.CutPrefix(raw, corootPrometheusReplayOperation+":")
	digest, _ = strings.CutSuffix(digest, corootPrometheusMemoryWindowSuffix)
	if !exact || !retentionDigest.MatchString(digest) || getenv("LONGHORN_V2_OPERATION") != corootPrometheusReplayOperation ||
		getenv("LONGHORN_V2_NODE") != "" || getenv("LONGHORN_V2_DATABASE") != "" {
		return "", errCorootPrometheusOffsiteArchive
	}
	return digest, authorizeWorkflow(getenv, raw)
}

type corootPrometheusReplayObservation struct {
	Original corootPrometheusSource
	Archive  corootPrometheusOffsiteArchive
}

func (c client) observeCorootPrometheusReplay(ctx context.Context, source string) (corootPrometheusReplayObservation, string, error) {
	var zero corootPrometheusReplayObservation
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	if c.context != "admin@prod" || !commandContextActive(ctx) || sourceCurrent(ctx, c.run, source) != nil {
		return zero, "", errCorootPrometheusOffsiteArchive
	}
	read := func() (corootPrometheusReplayObservation, error) {
		original, err := readCorootPrometheusSource(ctx, c)
		if err != nil {
			return zero, err
		}
		archive, err := c.selectCorootPrometheusOffsiteArchive(ctx, original, time.Now().UTC())
		return corootPrometheusReplayObservation{Original: original, Archive: archive}, err
	}
	before, err := read()
	if err != nil {
		return zero, "", err
	}
	after, err := read()
	if err != nil || after != before || sourceCurrent(ctx, c.run, source) != nil {
		return zero, "", errors.Join(err, errCorootPrometheusOffsiteArchive)
	}
	digest, err := keeperTemplateSHA(after)
	return after, digest, err
}

func corootPrometheusReplayReadCommand(ctx context.Context, input []byte, program string, args ...string) ([]byte, error) {
	if input != nil || !corootPrometheusReplayReadAllowed(program, args...) || !commandContextActive(ctx) {
		return nil, errCorootPrometheusOffsiteArchive
	}
	return inventoryExecuteCommand(ctx, program, args...)
}

func corootPrometheusReplayReadAllowed(program string, args ...string) bool {
	if corootPrometheusNativeSourceReadAllowed(program, args...) {
		return true
	}
	if program != "kubectl" || len(args) < 6 ||
		!slices.Equal(args[:3], []string{"--context=admin@prod", "--request-timeout=20s", "get"}) {
		return false
	}
	tail := args[4:]
	switch args[3] {
	case "backupstoragelocations.velero.io":
		return slices.Equal(tail, []string{"default", "--output=json", "--namespace=velero"})
	case "podvolumebackups.velero.io":
		return slices.Equal(tail, []string{"--output=json", "--namespace=velero"})
	case "backuprepositories.velero.io":
		return slices.Equal(tail, []string{"--output=json", "--namespace=velero"}) ||
			(kubeName.MatchString(tail[0]) && slices.Equal(tail[1:], []string{"--output=json", "--namespace=velero"}))
	case "backups.velero.io":
		return kubeName.MatchString(tail[0]) && slices.Equal(tail[1:], []string{"--output=json", "--namespace=velero"})
	}
	return false
}

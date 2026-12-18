package main

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/devantler-tech/platform/internal/apiservermemory"
)

const (
	corootPrometheusMemoryWindowSuffix = ":api-server-memory-window"
	corootPrometheusMemoryUnverified   = "unverified"
	corootPrometheusMemoryVerified     = "verified"
)

type corootPrometheusArchiveMemory struct {
	Status      string
	Observation apiservermemory.Observation `json:",omitzero"`
}

func (m corootPrometheusArchiveMemory) valid(source string, archiveStart time.Time) bool {
	switch m.Status {
	case "", corootPrometheusMemoryUnverified:
		return m.Observation == (apiservermemory.Observation{})
	case corootPrometheusMemoryVerified:
		return m.Observation.SourceSHA == source && m.Observation.Complete() &&
			!m.Observation.WindowEnd.After(archiveStart)
	default:
		return false
	}
}

func observeCorootPrometheusArchiveMemory(ctx context.Context, run, source string, pod benchmarkResource,
	archiveStart time.Time,
) corootPrometheusArchiveMemory {
	unknown := corootPrometheusArchiveMemory{Status: corootPrometheusMemoryUnverified}
	ctx, cancel := context.WithTimeout(ctx, 75*time.Second)
	defer cancel()
	cmd, err := corootPrometheusReplayPortForward(ctx, run, pod)
	if err != nil {
		return unknown
	}
	var report apiservermemory.Observation
	err = withPrometheusForward(cancel, cmd, func(addr string) error {
		var observationErr error
		report, observationErr = apiservermemory.Observe(ctx, func(ctx context.Context, path string) ([]byte, error) {
			switch {
			case path == apiservermemory.ControlPlanePath:
				return apiservermemory.KubectlRead(ctx, path)
			case strings.HasPrefix(path, apiservermemory.QueryPath+"?"):
				return queryForwardedPrometheus(ctx, addr, path, apiservermemory.MaxResponseBytes, 15*time.Second)
			default:
				return nil, errors.New("unexpected archive read")
			}
		})
		return observationErr
	})
	if err != nil {
		return unknown
	}
	report.SourceSHA = source
	verified := corootPrometheusArchiveMemory{Status: corootPrometheusMemoryVerified, Observation: report}
	if !verified.valid(source, archiveStart) {
		return unknown
	}
	return verified
}

package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"time"
)

const observeCorootApplicationOperation = "observe-coroot-v2-application"

func authorizeCorootApplicationObservation(getenv func(string) string) error {
	if getenv("LONGHORN_V2_OPERATION") != observeCorootApplicationOperation ||
		getenv("LONGHORN_V2_NODE") != "" || getenv("LONGHORN_V2_DATABASE") != "" {
		return errCorootApplicationStorage
	}
	return authorizeWorkflow(getenv, observeCorootApplicationOperation)
}

func corootApplicationReadCommand(ctx context.Context, input []byte, program string, args ...string) ([]byte, error) {
	if input != nil || !corootApplicationReadAllowed(program, args...) || !commandContextActive(ctx) {
		return nil, errCorootApplicationStorage
	}
	return inventoryExecuteCommand(ctx, program, args...)
}

func corootApplicationReadAllowed(program string, args ...string) bool {
	if program == "git" || program == "talosctl" {
		return inventoryReadAllowed(program, args...)
	}
	if program != "kubectl" || len(args) < 5 ||
		!slices.Equal(args[:3], []string{"--context=admin@prod", "--request-timeout=20s", "get"}) {
		return false
	}
	switch args[3] {
	case "volumeattachments.storage.k8s.io":
		return slices.Equal(args[4:], []string{"--output=json"})
	case "endpointslices.discovery.k8s.io":
		return slices.Equal(args[4:], []string{"--output=json", "--namespace=" + corootApplicationNamespace})
	}
	if len(args) < 6 {
		return false
	}
	name, tail := args[4], args[5:]
	switch args[3] {
	case "node":
		return providerStatsWorker.MatchString(name) && slices.Equal(tail, []string{"--output=json"})
	case "persistentvolume":
		return benchmarkDynamicVolume.MatchString(name) && slices.Equal(tail, []string{"--output=json"})
	case "statefulset", "poddisruptionbudget", "service":
		if name != corootApplication {
			return false
		}
	case "pod":
		if name != corootApplication+"-0" && name != corootApplication+"-1" {
			return false
		}
	case "persistentvolumeclaim":
		if name != "data-"+corootApplication+"-0" && name != "data-"+corootApplication+"-1" {
			return false
		}
	default:
		return false
	}
	return slices.Equal(tail, []string{"--output=json", "--namespace=" + corootApplicationNamespace})
}

func runCorootApplicationObservation(ctx context.Context, source, token string) (string, error) {
	if token == "" {
		return "", errCorootApplicationStorage
	}
	ctx, cancel := context.WithTimeout(ctx, 4*time.Minute)
	defer cancel()
	c := client{context: "admin@prod", run: corootApplicationReadCommand}
	c.readProviderVolume = func(ctx context.Context, handle string) (object, error) {
		return readOpenBaoProviderVolume(ctx, nil, token, handle)
	}
	if err := sourceCurrent(ctx, c.run, source); err != nil {
		return "", err
	}
	before, err := readCorootApplicationSources(ctx, c)
	if err != nil {
		return "", err
	}
	after, err := readCorootApplicationSources(ctx, c)
	if err != nil || before != after || !commandContextActive(ctx) {
		return "", errCorootApplicationStorage
	}
	if err := sourceCurrent(ctx, c.run, source); err != nil {
		return "", err
	}
	return corootApplicationScope(after)
}

func corootApplicationScope(sources corootApplicationSources) (string, error) {
	scope, err := json.Marshal(struct {
		Version     int
		Sources     corootApplicationSources
		Destination string
	}{1, sources, corootApplicationVolumeSize})
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(scope)), nil
}

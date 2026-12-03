package main

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestFleetDMMySQLObservationRequiresConfirmedMainDispatch(t *testing.T) {
	input := map[string]string{
		"LONGHORN_V2_OPERATION": fleetDMMySQLObservationOperation,
		"LONGHORN_V2_CONFIRM":   fleetDMMySQLObservationOperation,
		"GITHUB_EVENT_NAME":     "workflow_dispatch",
		"GITHUB_REF":            "refs/heads/main",
		"GITHUB_RUN_ATTEMPT":    "1",
		"GITHUB_ACTIONS":        "true",
		"GITHUB_REPOSITORY":     "devantler-tech/platform",
		"GITHUB_WORKFLOW_REF":   "devantler-tech/platform/.github/workflows/prepare-longhorn-v2-node.yaml@refs/heads/main",
		"RUNNER_ENVIRONMENT":    "github-hosted",
		"GITHUB_SHA":            strings.Repeat("a", 40),
		"GITHUB_RUN_ID":         "12345678901",
	}
	get := func(key string) string { return input[key] }
	if err := authorizeFleetDMMySQLObservation(get); err != nil {
		t.Fatal(err)
	}
	input["LONGHORN_V2_DATABASE"] = "unrelated"
	if err := authorizeFleetDMMySQLObservation(get); err == nil {
		t.Fatal("an unrelated database selector must never be accepted")
	}
	delete(input, "LONGHORN_V2_DATABASE")
	input["GITHUB_RUN_ATTEMPT"] = "2"
	if err := authorizeFleetDMMySQLObservation(get); err == nil {
		t.Fatal("a rerun must never be accepted")
	}
}

func TestFleetDMMySQLReadUsesTheApplicationRoleAndAFixedQuery(t *testing.T) {
	const identity = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	result := identity + "\t8.4.10\t1\t1\t2\n"
	c := client{context: "admin@prod", run: func(_ context.Context, input []byte, program string, args ...string) ([]byte, error) {
		if input != nil || program != "kubectl" ||
			!slices.Equal(args, []string{"--context=admin@prod", "--request-timeout=20s", "exec", "fleetdm-mysql-0", "--namespace=fleetdm",
				"--container=mysql", "--pod-running-timeout=10s", "--", "/bin/sh", "-euc", fleetDMMySQLMetadataCommand, "mysql-read", fleetDMMySQLMetadataQuery}) {
			return nil, errors.New("unexpected SQL command")
		}
		return []byte(result), nil
	}}
	if uuid, err := readFleetDMMySQLIdentity(t.Context(), c); err != nil || uuid != identity {
		t.Fatalf("the running Fleet schema and writer were not verified: %v", err)
	}
	for _, invalid := range []string{
		identity + "\t8.4.11\t1\t1\t2\n",
		identity + "\t8.4.10\t0\t1\t2\n",
		identity + "\t8.4.10\t1\t0\t2\n",
		identity + "\t8.4.10\t1\t1\t1\n",
		"unknown\t8.4.10\t1\t1\t2\n",
		result + result,
	} {
		if _, err := parseFleetDMMySQLIdentity([]byte(invalid)); err == nil {
			t.Errorf("incomplete or different server accepted for %q", invalid)
		}
	}
}

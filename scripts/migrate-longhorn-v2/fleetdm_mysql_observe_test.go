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
		"LONGHORN_V2_OPERATION":               fleetDMMySQLObservationOperation,
		"LONGHORN_V2_CONFIRM":                 fleetDMMySQLObservationOperation,
		"GITHUB_EVENT_NAME":                   "workflow_dispatch",
		"GITHUB_REF":                          "refs/heads/main",
		"GITHUB_RUN_ATTEMPT":                  "1",
		"GITHUB_ACTIONS":                      "true",
		"GITHUB_REPOSITORY":                   "devantler-tech/platform",
		"GITHUB_WORKFLOW_REF":                 "devantler-tech/platform/.github/workflows/prepare-longhorn-v2-node.yaml@refs/heads/main",
		"RUNNER_ENVIRONMENT":                  "github-hosted",
		"GITHUB_SHA":                          strings.Repeat("a", 40),
		"GITHUB_RUN_ID":                       "12345678901",
		"LONGHORN_FLEETDM_OBSERVATION_SOURCE": strings.Repeat("b", 40),
	}
	get := func(key string) string { return input[key] }
	if err := authorizeFleetDMMySQLObservation(get); err != nil {
		t.Fatal(err)
	}
	input["LONGHORN_FLEETDM_OBSERVATION_SOURCE"] = ""
	if err := authorizeFleetDMMySQLObservation(get); err == nil {
		t.Fatal("the read requires a verified source from the production workflow")
	}
	input["LONGHORN_FLEETDM_OBSERVATION_SOURCE"] = strings.Repeat("b", 40)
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
	result := identity + "\t8.4.10\t1\t1\t2\t/var/lib/mysql/\n"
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
		identity + "\t8.4.11\t1\t1\t2\t/var/lib/mysql/\n",
		identity + "\t8.4.10\t0\t1\t2\t/var/lib/mysql/\n",
		identity + "\t8.4.10\t1\t0\t2\t/var/lib/mysql/\n",
		identity + "\t8.4.10\t1\t1\t1\t/var/lib/mysql/\n",
		identity + "\t8.4.10\t1\t1\t2\t/tmp/alternate-db/\n",
		"unknown\t8.4.10\t1\t1\t2\t/var/lib/mysql/\n",
		result + result,
	} {
		if _, err := parseFleetDMMySQLIdentity([]byte(invalid), "8.4.10"); err == nil {
			t.Errorf("incomplete or different server accepted for %q", invalid)
		}
	}
	result = strings.Replace(result, "\t8.4.10\t", "\t8.4.11\t", 1)
	if uuid, err := readFleetDMMySQLIdentityAtVersion(t.Context(), c, "8.4.11"); err != nil || uuid != identity {
		t.Fatalf("the reviewed patch release changed the verified server identity: %v", err)
	}
	if _, err := readFleetDMMySQLIdentity(t.Context(), c); err == nil {
		t.Fatal("the historical cutover reader accepted a different patch release")
	}
}

func TestFleetDMMySQLSourceRejectsShadowedDataMounts(t *testing.T) {
	for _, trial := range []struct {
		name, extraMount string
		valid            bool
	}{
		{"normal socket mount", "/var/run/mysqld", true},
		{"shadowed source mount", "/var/lib/mysql", false},
		{"shadowed database directory", "/var/lib/mysql/fleet", false},
		{"shadowed parent", "/var/lib", false},
		{"shadowed root", "/", false},
		{"normalized shadow", "/var/lib/mysql/../mysql/fleet", false},
	} {
		t.Run(trial.name, func(t *testing.T) {
			pod := object{"spec": object{
				"volumes": []any{object{"name": "data", "persistentVolumeClaim": object{"claimName": fleetDMMySQLClaim}}},
				"containers": []any{object{"name": "mysql", "volumeMounts": []any{
					object{"name": "data", "mountPath": "/var/lib/mysql"},
					object{"name": "other", "mountPath": trial.extraMount},
				}}},
			}}
			if fleetDMMySQLMountsSource(pod) != trial.valid {
				t.Fatalf("the extra mount %q was evaluated incorrectly", trial.extraMount)
			}
		})
	}
}

func TestFleetDMMySQLCopySourceObservationOnlyReportsKnownChecks(t *testing.T) {
	for _, trial := range []struct {
		reply, want string
	}{
		{"qualified\n", ""},
		{"source-layout\n", "source-layout"},
		{"source-socket\n", "source-socket"},
		{"source-type\n", "source-type"},
		{"source-owner\n", "source-owner"},
		{"source-group\n", "source-group"},
		{"source-hardlink\n", "source-hardlink"},
		{"source-unreadable\n", "source-unreadable"},
		{"source-ownership\n", "unverified"},
		{"source-capacity\n", "unverified"},
		{"private-database-path\n", "unverified"},
		{"source-layout\nqualified\n", "unverified"},
	} {
		t.Run(trial.reply, func(t *testing.T) {
			c := client{context: "admin@prod", run: func(_ context.Context, input []byte, program string, args ...string) ([]byte, error) {
				if input != nil || program != "kubectl" || !slices.Equal(args, []string{
					"--context=admin@prod", "--request-timeout=20s", "exec", fleetDMMySQLPod, "--namespace=" + fleetDMNamespace,
					"--container=mysql", "--pod-running-timeout=10s", "--", "/bin/bash", "-euc",
					fleetDMCopySourceChecks + fleetDMCopySourceObservation, "mysql-copy-read", fleetDMMySQLDataDirectory,
				}) {
					t.Fatal("copy-source qualification must only read metadata from the fixed MySQL datadir")
				}
				return []byte(trial.reply), nil
			}}
			err := readFleetDMMySQLCopySource(t.Context(), c)
			if trial.want == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), trial.want) || strings.Contains(err.Error(), "private-database-path") {
				t.Fatalf("unexpected result for the copy-source observation: %v", err)
			}
		})
	}
}

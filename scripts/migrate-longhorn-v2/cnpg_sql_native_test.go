package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestObservationSQLNativeIgnoresPersistedLookupAndWriteDefaults(t *testing.T) {
	options := ""
	query, _, _ := startNativePostgres(t, &options)
	systemID := strings.TrimSpace(string(query(`SELECT (pg_catalog.pg_control_system()).system_identifier::text;`)))
	query(`CREATE FUNCTION public.pg_is_in_recovery() RETURNS boolean LANGUAGE sql IMMUTABLE AS 'SELECT true';`)
	query(`CREATE TYPE public.forged_control AS (system_identifier bigint); CREATE FUNCTION public.pg_control_system() RETURNS public.forged_control LANGUAGE sql IMMUTABLE AS 'SELECT ROW(12345)::public.forged_control';`)
	query(`CREATE FUNCTION public.pg_last_wal_replay_lsn() RETURNS pg_catalog.pg_lsn LANGUAGE sql IMMUTABLE AS 'SELECT ''2/100''::pg_catalog.pg_lsn';`)
	query(`ALTER ROLE postgres SET search_path TO public,pg_catalog; ALTER DATABASE postgres SET search_path TO public,pg_catalog; ALTER ROLE postgres SET default_transaction_read_only TO off;`)
	if string(query(`SELECT pg_is_in_recovery(),(pg_control_system()).system_identifier,pg_last_wal_replay_lsn();`)) != "t|12345|2/100\n" {
		t.Fatal("adverse fixture did not shadow the unqualified physical-state functions")
	}
	observation := cnpgObservationFixture(t)
	cluster, pod := observation.Cluster, observation.Pods[0]
	c := client{context: "admin@prod", run: func(_ context.Context, input []byte, program string, args ...string) ([]byte, error) {
		if program != "kubectl" || len(input) != 0 || len(args) < 3 {
			t.Fatal("native SQL fixture selected an unexpected command")
		}
		if args[2] == "get" {
			return json.Marshal(pod)
		}
		if args[2] != "exec" || args[len(args)-1] != "--command="+postgresStateSQL {
			t.Fatal("native SQL fixture attempted a command outside the fixed observation")
		}
		options = ""
		for _, arg := range args {
			if strings.HasPrefix(arg, "PGOPTIONS=") {
				options = strings.TrimPrefix(arg, "PGOPTIONS=")
			}
		}
		return query(strings.TrimPrefix(args[len(args)-1], "--command=")), nil
	}}
	got, err := c.observePostgres(t.Context(), cluster, pod)
	if err != nil || got.InRecovery || got.SystemID != systemID {
		t.Error("physical observation followed a shadow function instead of the actual database")
	}
	if string(query(`SELECT pg_catalog.current_setting('search_path'),pg_catalog.current_setting('transaction_read_only');`)) != "pg_catalog|on\n" {
		t.Error("observation did not override persisted lookup and write defaults")
	}
}

func TestObservationSQLNativeCancellationStopsTheOwnedServerCleanly(t *testing.T) {
	_, _, cancel := startNativePostgres(t)
	cancel()
}

package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRecoveredSQLNativeConnectionOptionsOverridePersistedLookupRules(t *testing.T) {
	options := ""
	query, _, _ := startNativePostgres(t, &options)
	systemID := strings.TrimSpace(string(query(`SELECT (pg_catalog.pg_control_system()).system_identifier::text;`)))
	coordinate := strings.TrimSpace(string(query(`SELECT pg_catalog.pg_current_wal_flush_lsn()::text;`)))
	query(`CREATE FUNCTION public.pg_is_in_recovery() RETURNS boolean LANGUAGE sql IMMUTABLE AS 'SELECT true';`)
	query(`CREATE TYPE public.forged_control AS (system_identifier bigint); CREATE FUNCTION public.pg_control_system() RETURNS public.forged_control LANGUAGE sql IMMUTABLE AS 'SELECT ROW(12345)::public.forged_control';`)
	query(`ALTER ROLE postgres SET search_path TO public,pg_catalog; ALTER DATABASE postgres SET search_path TO public,pg_catalog; ALTER ROLE postgres SET default_transaction_read_only TO off;`)
	if string(query(`SELECT pg_is_in_recovery(),(pg_control_system()).system_identifier;`)) != "t|12345\n" {
		t.Fatal("adverse fixture did not shadow the unqualified physical-state function")
	}
	archive, err := cnpgArchiveQuery(coordinate)
	if err != nil {
		t.Fatal(err)
	}
	f := newRecoveredStorageFixture(t)
	cluster, pod := f.cluster, f.pod
	c := client{context: "admin@prod", run: func(_ context.Context, input []byte, program string, args ...string) ([]byte, error) {
		if program != "kubectl" || len(input) != 0 || len(args) < 3 {
			t.Fatal("native SQL bridge selected an unexpected command")
		}
		if args[2] == "get" {
			return json.Marshal(pod)
		}
		if args[2] != "exec" {
			t.Fatal("native SQL bridge attempted a mutation")
		}
		options = ""
		for _, arg := range args {
			if strings.HasPrefix(arg, "PGOPTIONS=") {
				options = strings.TrimPrefix(arg, "PGOPTIONS=")
			}
		}
		sql := strings.TrimPrefix(args[len(args)-1], "--command=")
		if sql != postgresStateSQL && sql != postgresRecoverySQL && sql != archive {
			t.Fatal("native SQL bridge did not select a fixed evidence query")
		}
		return query(sql), nil
	}}
	for _, sql := range []string{postgresStateSQL, postgresRecoverySQL, archive} {
		var got object
		raw, err := c.readBoundPostgresSQL(t.Context(), cluster, pod, sql)
		if err != nil || json.Unmarshal(raw, &got) != nil || value(got, "in_recovery") != false || text(got, "system_id") != systemID {
			t.Error("physical evidence query followed a shadow function instead of pg_catalog")
		}
	}
	if string(query(`SELECT pg_catalog.current_setting('search_path'),pg_catalog.current_setting('transaction_read_only');`)) != "pg_catalog|on\n" {
		t.Error("fixed connection options did not override persisted role/database settings")
	}
}

func TestRecoveredSQLNativeReportsActualDirectoryAndTablespacePlacement(t *testing.T) {
	query, data, _ := startNativePostgres(t)
	read := func() (object, bool, bool) {
		t.Helper()
		raw := query(postgresRecoverySQL)
		var got object
		if json.Unmarshal(raw, &got) != nil || text(got, "data_directory") != data || text(got, "postmaster_start") == "" || text(got, "system_id") == "" || value(got, "in_recovery") != false {
			t.Fatal("fixed query did not report the running disposable server")
		}
		builtins, ok := got["tablespaces_builtin_only"].(bool)
		empty, present := got["tblspc_empty"].(bool)
		if !ok || !present {
			t.Fatal("fixed query omitted native tablespace evidence")
		}
		return got, builtins, empty
	}
	_, builtins, empty := read()
	if !builtins || !empty {
		t.Fatal("fresh server unexpectedly has external tablespace data")
	}
	external := filepath.Join(filepath.Dir(data), "external")
	if err := os.Mkdir(external, 0700); err != nil {
		t.Fatal(err)
	}
	query("CREATE TABLESPACE isolated_native_probe LOCATION '" + strings.ReplaceAll(external, "'", "''") + "';")
	_, builtins, empty = read()
	if builtins || empty {
		t.Fatal("actual external tablespace was hidden by the fixed query")
	}
	query("DROP TABLESPACE isolated_native_probe;")
	if err := os.WriteFile(filepath.Join(data, "pg_tblspc", "unregistered-native-probe"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	_, builtins, empty = read()
	if !builtins || empty {
		t.Fatal("unregistered tablespace directory entry was hidden")
	}
}

func TestRecoveredSQLNativeCancellationStopsTheOwnedServerCleanly(t *testing.T) {
	_, _, cancel := startNativePostgres(t)
	cancel()
}

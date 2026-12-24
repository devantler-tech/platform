package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
)

type pairedFixtureImport struct {
	Binding        pairedRestoreBinding `json:"binding"`
	PortalSHA256   string               `json:"portalSha256"`
	IdentitySHA256 string               `json:"identitySha256"`
}

type pairedFixtureDestination struct {
	cluster, database, archive, digest string
	revision                           pairedRestoreRevision
}

type pairedFixturePrimary struct{ name, uid string }

var pairedFixtureInstanceNumber = regexp.MustCompile(`^[1-9][0-9]{0,5}$`)

// Only the protected run's fictional archives enter this path. Both archives
// and both empty destinations are checked before either restore begins.
func (k client) importPairedFixture(run, directory string, input pairedFixtureImport) error {
	if !digits.MatchString(run) || run != input.Binding.Run || !filepath.IsAbs(directory) ||
		!pairedReplaySHA256.MatchString(input.PortalSHA256) || !pairedReplaySHA256.MatchString(input.IdentitySHA256) ||
		input.PortalSHA256 == input.IdentitySHA256 || !k.matchesPairedRestoreBinding(input.Binding) {
		return errRefused
	}
	root, err := os.OpenRoot(directory)
	if err != nil {
		return errRefused
	}
	defer func() { _ = root.Close() }()

	namespace := pairedRestoreNamespace + run
	destinations := [...]pairedFixtureDestination{
		{cluster: "portal-restore", database: databaseName, archive: "portal.dump", digest: input.PortalSHA256, revision: input.Binding.Portal},
		{cluster: "identity-restore", database: "zitadel", archive: "customer-identity.dump", digest: input.IdentitySHA256, revision: input.Binding.Identity},
	}
	var archives [len(destinations)][]byte
	var primaries [len(destinations)]pairedFixturePrimary
	for index, dest := range destinations {
		archive, err := readPairedFixtureArchive(root, dest)
		if err != nil {
			return err
		}
		primary, err := k.pairedFixturePrimary(run, namespace, dest)
		if err != nil || !k.pairedFixtureDatabaseEmpty(namespace, primary.name, dest.database) {
			return errRefused
		}
		archives[index], primaries[index] = archive, primary
	}
	for index, dest := range destinations {
		if !k.matchesPairedRestoreBinding(input.Binding) {
			return errRefused
		}
		primary, err := k.pairedFixturePrimary(run, namespace, dest)
		if err != nil || primary != primaries[index] || !k.pairedFixtureDatabaseEmpty(namespace, primary.name, dest.database) {
			return errRefused
		}
		if _, err := k.call(namespace, archives[index], "exec", primary.name, "--stdin", "--container=postgres", "--",
			"pg_restore", "--username=postgres", "--no-password", "--exit-on-error", "--single-transaction", "--dbname="+dest.database); err != nil {
			return errRefused
		}
		current, err := k.pairedFixturePrimary(run, namespace, dest)
		if err != nil || current != primary || !k.matchesPairedRestoreBinding(input.Binding) {
			return errRefused
		}
		if dest.database == databaseName && !k.pairedFixtureDatabaseHolds(namespace, primary.name, dest.database, pairedPortalRuntimeConnectSQL) {
			return refusal{"fixture-import-runtime-connect"}
		}
	}
	return k.ctx.Err()
}

func readPairedFixtureArchive(root *os.Root, dest pairedFixtureDestination) ([]byte, error) {
	const limit = 16 << 20
	file, err := root.OpenFile(dest.archive, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, errRefused
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > limit {
		return nil, errRefused
	}
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil || len(data) > limit || !bytes.HasPrefix(data, []byte("PGDMP")) {
		return nil, errRefused
	}
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != dest.digest {
		return nil, errRefused
	}
	return data, nil
}

func (k client) pairedFixturePrimary(run, namespace string, dest pairedFixtureDestination) (pairedFixturePrimary, error) {
	cluster, err := k.pairedRestoreCluster(run, namespace, dest.cluster, dest.revision)
	if err != nil {
		return pairedFixturePrimary{}, err
	}
	name := str(cluster, "status", "currentPrimary")
	instance, found := strings.CutPrefix(name, dest.cluster+"-")
	if !found || !pairedFixtureInstanceNumber.MatchString(instance) {
		return pairedFixturePrimary{}, errRefused
	}
	pod, err := k.get(namespace, "pods", name)
	uid := str(pod, "metadata", "uid")
	if err != nil || !matchesPairedResource(pod, "v1", "Pod", run, namespace, name) || !uuid.MatchString(uid) ||
		str(pod, "metadata", "labels", "cnpg.io/cluster") != dest.cluster ||
		str(pod, "metadata", "labels", "cnpg.io/instanceRole") != "primary" ||
		str(pod, "status", "phase") != "Running" || !ready(pod, "Ready") || !pairedClusterOwns(pod, dest.cluster, dest.revision.UID) {
		return pairedFixturePrimary{}, errRefused
	}
	return pairedFixturePrimary{name: name, uid: uid}, nil
}

const pairedEmptyFixtureSQL = `SELECT NOT EXISTS (
	SELECT 1 FROM pg_namespace WHERE NOT starts_with(nspname, 'pg_') AND nspname NOT IN ('information_schema', 'public')
) AND NOT EXISTS (
	SELECT 1 FROM pg_depend WHERE refclassid='pg_namespace'::regclass AND refobjid='public'::regnamespace
)`

const pairedPortalRuntimeRoleSQL = ` AND EXISTS (
	SELECT 1 FROM pg_roles WHERE rolname='portal_runtime' AND rolcanlogin AND NOT rolinherit
		AND NOT rolsuper AND NOT rolbypassrls AND NOT rolcreatedb AND NOT rolcreaterole AND NOT rolreplication
)`

// CloudNativePG 1.31 and later close a new database to every role that neither
// owns it nor was granted CONNECT. The archive holds no database-level grant,
// because it is restored into a database that already exists.
const pairedPortalRuntimeConnectSQL = `GRANT CONNECT ON DATABASE portal TO portal_runtime;
SELECT has_database_privilege('portal_runtime', 'portal', 'CONNECT')`

func (k client) pairedFixtureDatabaseEmpty(namespace, pod, database string) bool {
	query := pairedEmptyFixtureSQL
	if database == databaseName {
		query += pairedPortalRuntimeRoleSQL
	}
	return k.pairedFixtureDatabaseHolds(namespace, pod, database, query)
}

// pairedFixtureDatabaseHolds runs one statement list and accepts only a single true.
func (k client) pairedFixtureDatabaseHolds(namespace, pod, database, query string) bool {
	result, err := k.call(namespace, nil, "exec", pod, "--container=postgres", "--", "psql", "--username=postgres",
		"--dbname="+database, "--no-password", "--no-psqlrc", "--set=ON_ERROR_STOP=1",
		"--tuples-only", "--no-align", "--quiet", "--command="+query)
	return err == nil && bytes.Equal(result, []byte("t\n"))
}

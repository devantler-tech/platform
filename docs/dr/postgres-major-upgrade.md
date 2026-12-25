# PostgreSQL major upgrades

CloudNativePG upgrades a database to a new PostgreSQL major in place, with
`pg_upgrade`, when its `imageName` moves to that major. The database is offline
until the upgrade ends. Upgrade one database per change.

## The archive rule

`pg_upgrade` starts a new database system on timeline 1. The Barman Cloud plugin
does not separate the archives, and the operator accepts an image-only change, so
the new major's backups and WAL would mix with the old major's. A database that
archives WAL therefore changes two fields together:

```yaml
spec:
  imageName: ghcr.io/cloudnative-pg/postgresql:19.0-system-trixie
  plugins:
    - name: barman-cloud.cloudnative-pg.io
      parameters:
        serverName: coroot-db-pg19
```

`scripts/guard-postgres-major-archive.sh` refuses a change that moves only one of
them. CI runs it on every manifest change. PostgreSQL 18 archives predate the
rule and keep their names.

The old archive stays restorable on its own major only: PostgreSQL 19 cannot
start an 18 backup, and recovery cannot cross the upgrade. Retention follows the
archive in use, so nothing prunes the old one. Delete it by an explicit, reviewed
step once the new archive covers the 30-day window.

## Rehearsal

`Rehearse PostgreSQL Major Upgrade` runs on every pull request that moves a
PostgreSQL, operator or plugin pin, and by manual dispatch. On a disposable kind
cluster it copies `coroot-db`, restores the old archive, refuses the image-only
change, upgrades with a separate archive, and restores both archives. Its summary
gives the interruption, the recovery times and the extension versions.

```bash
gh workflow run rehearse-postgres-major-upgrade.yaml --repo devantler-tech/platform --ref <branch>

# Against a kind cluster you created for it
KUBE_CONTEXT=kind-<name> bash scripts/rehearse-postgres-major-upgrade.sh

# Only write the manifests; no cluster
bash scripts/rehearse-postgres-major-upgrade.sh render <directory>
```

It does not cover the applications' own queries, Longhorn, Cilium or Kyverno.

## Stop conditions

Do not start, or stop before the next database, when any of these holds:

- The rehearsal for the exact image and operator pins has not passed.
- The database is not healthy with every instance ready, or a storage migration
  of it is unfinished.
- A WAL-archiving database has no base backup completed that day, or
  `ContinuousArchiving` is not True.
- The application has no statement or test that covers the new major.
- For `umami-db`: `scripts/restore-umami-rebuild` still accepts only PostgreSQL
  18 images and archive names without `-pg19`. A cluster rebuild could not
  restore it.
- After an upgrade: the upgrade Job failed, WAL is not archiving to the new
  archive, or the first base backup on the new major has not completed.

If the upgrade Job fails, revert the image **and** `serverName` in one change.
The operator deletes the Job and starts the old major on its untouched data. Once
the new major has started there is no way back in place: recover the old archive
into a new database, which loses everything written since.
The last writes before the upgrade can be missing from the old archive too: the
rehearsal, writing one row a second, lost three.

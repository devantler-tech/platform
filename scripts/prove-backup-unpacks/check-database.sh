#!/usr/bin/env bash
# Runs in the PostgreSQL image, on a restored copy of a database (databases.go).
# Each step has its own exit code. The output stays in the cluster.
# Kubernetes turns two dollar signs in a container's command into one, so none stand together here.
set -euo pipefail
export PGHOST=/tmp PGUSER=postgres PGDATA=/restored/pgdata
[ -s "$PGDATA/PG_VERSION" ] || exit 10
# This copy starts on its own: it follows no other server and sends nothing.
for marker in standby.signal recovery.signal postmaster.pid; do
  if [ -e "$PGDATA/$marker" ]; then mv "$PGDATA/$marker" /tmp/; fi
done
chmod 0700 "$PGDATA"
echo 'local all all trust' >/tmp/hba.conf
: >/tmp/ident.conf
: >/tmp/postgresql.conf
postgres -D "$PGDATA" -c config_file=/tmp/postgresql.conf -c hba_file=/tmp/hba.conf -c ident_file=/tmp/ident.conf \
  -c listen_addresses= -c unix_socket_directories=/tmp -c dynamic_shared_memory_type=mmap -c shared_buffers=64MB \
  -c wal_level=logical -c max_replication_slots=64 -c max_worker_processes=32 -c archive_mode=off \
  -c primary_conninfo= -c max_logical_replication_workers=0 -c autovacuum=off -c max_parallel_maintenance_workers=0 &
server=$!
ready=
for _ in $(seq 150); do
  kill -0 "$server" 2>/dev/null || exit 11
  if psql -d postgres -Atqc 'SELECT 1' >/dev/null 2>&1; then
    ready=yes
    break
  fi
  sleep 2
done
[ -n "$ready" ] || exit 11
# Every table and index, and every row against its indexes.
pg_amcheck --all --install-missing --heapallindexed >/dev/null || exit 12
# amcheck looks from the table to the index only. A table copied earlier than its
# index lacks rows that the index still names, so look the other way too.
looked=0
psql -d "$DATABASE" -v ON_ERROR_STOP=1 -q >/dev/null 2>/tmp/look <<'SQL' || looked=$?
CREATE EXTENSION IF NOT EXISTS pageinspect;
DO $check$
DECLARE pair record; missing bigint;
BEGIN
  FOR pair IN
    SELECT i.indexrelid::regclass::text AS idx, i.indrelid::regclass::text AS tab,
      pg_relation_size(i.indexrelid) / 8192 AS idx_pages, pg_relation_size(i.indrelid) / 8192 AS tab_pages
    FROM pg_index i JOIN pg_class x ON x.oid = i.indexrelid JOIN pg_am a ON a.oid = x.relam
    WHERE a.amname = 'btree' AND x.relkind = 'i' AND x.relpersistence = 'p' AND i.indisvalid
  LOOP
    WITH leaves AS (
      SELECT s.blkno, s.btpo_next FROM generate_series(1, pair.idx_pages - 1) b, bt_page_stats(pair.idx, b) s WHERE s.type = 'l'
    ), entries AS (
      -- The first item of a page that has a right neighbour is a boundary, not an entry.
      SELECT unnest(coalesce(t.tids, ARRAY[t.htid])) AS tid FROM leaves l, bt_page_items(pair.idx, l.blkno) t
      WHERE NOT (l.btpo_next <> 0 AND t.itemoffset = 1)
    ), wanted AS (
      SELECT ((tid::text::point)[0])::bigint AS page, ((tid::text::point)[1])::int AS item FROM entries
    ), present AS (
      SELECT p.page, h.lp AS item FROM (SELECT DISTINCT page FROM wanted WHERE page < pair.tab_pages) p,
        heap_page_items(get_raw_page(pair.tab, p.page)) h WHERE h.lp_flags <> 0
    )
    SELECT count(*) INTO missing FROM wanted w LEFT JOIN present p USING (page, item) WHERE p.page IS NULL;
    IF missing > 0 THEN RAISE EXCEPTION 'an index names rows that its table does not hold'; END IF;
  END LOOP;
END $check$;
SQL
cat /tmp/look >&2
# 13 is a finding about the copy, 17 a look that did not work.
if grep -q 'an index names rows that its table does not hold' /tmp/look; then exit 13; fi
[ "$looked" -eq 0 ] || exit 17
# Every value of every table can be read.
pg_dump -d "$DATABASE" --no-sync >/dev/null || exit 14
filled=0
while read -r table; do
  [ -n "$(psql -d "$DATABASE" -Atqc "SELECT 1 FROM $table LIMIT 1")" ] && filled=$((filled + 1))
done < <(psql -d "$DATABASE" -Atqc "SELECT format('%I.%I', schemaname, relname) FROM pg_stat_user_tables")
[ "$filled" -gt 0 ] || exit 15
kill -INT "$server"
wait "$server" || exit 16

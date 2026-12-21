\set ON_ERROR_STOP on

BEGIN;

SELECT set_config('umami_rebuild.original_oid', :'original_oid', true);
SELECT set_config('umami_rebuild.recovered_oid', :'recovered_oid', true);
SELECT set_config('umami_rebuild.recovered_name', :'recovered_name', true);
SELECT set_config('umami_rebuild.retained_name', :'retained_name', true);

DO $guard$
BEGIN
    IF current_database() <> 'postgres' OR current_user <> 'postgres'
       OR NOT EXISTS (
           SELECT FROM pg_database
           WHERE datname = 'umami' AND oid = current_setting('umami_rebuild.original_oid')::oid
             AND NOT datallowconn
       )
       OR NOT EXISTS (
           SELECT FROM pg_database
           WHERE datname = current_setting('umami_rebuild.recovered_name')
             AND oid = current_setting('umami_rebuild.recovered_oid')::oid
             AND datallowconn AND pg_get_userbyid(datdba) = 'umami'
       )
       OR EXISTS (
           SELECT FROM pg_database WHERE datname = current_setting('umami_rebuild.retained_name')
       ) THEN
        RAISE EXCEPTION 'the Umami recovery databases changed before cutover';
    END IF;
END;
$guard$;

-- PostgreSQL rejects either rename if a client is connected. Keep both
-- names unchanged if either statement fails.
ALTER DATABASE umami RENAME TO :"retained_name";
ALTER DATABASE :"recovered_name" RENAME TO umami;

COMMIT;

\set ON_ERROR_STOP on

SELECT set_config('umami_rebuild.original_oid', :'original_oid', false);

DO $guard$
BEGIN
    IF current_database() <> 'umami' OR current_user <> 'postgres'
       OR NOT EXISTS (
           SELECT FROM pg_database
           WHERE datname = current_database()
             AND oid = current_setting('umami_rebuild.original_oid')::oid
             AND datallowconn
       ) THEN
        RAISE EXCEPTION 'expected the fresh Umami database';
    END IF;
END;
$guard$;

-- This session stays open for the checks, but PostgreSQL requires a different
-- session to disallow connections to the current database.
\! psql -X -w -U postgres -d postgres -v ON_ERROR_STOP=1 -c 'ALTER DATABASE umami ALLOW_CONNECTIONS false'
\if :SHELL_ERROR
    DO $$ BEGIN RAISE EXCEPTION 'could not fence the fresh Umami database'; END $$;
\endif

DO $guard$
DECLARE
    relation record;
    occupied boolean;
BEGIN
    -- Idle application or monitoring pools can remain connected after login
    -- is fenced. Active or unrecognized sessions still block cutover.
    PERFORM pg_terminate_backend(pid, 2000)
    FROM pg_stat_activity
    WHERE datname = current_database() AND backend_type = 'client backend'
      AND state = 'idle' AND usename IN ('umami', 'umami_blue', 'umami_green', 'coroot_monitor');
    PERFORM pg_stat_clear_snapshot();

    IF EXISTS (
        SELECT FROM pg_stat_activity
        WHERE datname = current_database() AND pid <> pg_backend_pid()
    ) THEN
        RAISE EXCEPTION 'the fresh Umami database still has another session';
    END IF;

    FOR relation IN
        SELECT n.nspname, c.relname, c.relkind
        FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
        WHERE n.nspname NOT IN ('pg_catalog', 'information_schema')
          AND NOT starts_with(n.nspname, 'pg_toast')
          AND NOT starts_with(n.nspname, 'pg_temp_')
          AND c.relkind IN ('r', 'p', 'f', 'm')
          AND (n.nspname, c.relname) <> ('public', '_prisma_migrations')
    LOOP
        IF relation.relkind = 'f' THEN
            RAISE EXCEPTION 'the fresh Umami database contains a foreign table';
        END IF;
        IF (relation.nspname, relation.relname) = ('public', 'user') THEN
            EXECUTE 'SELECT EXISTS (SELECT FROM public."user" WHERE username IS DISTINCT FROM ''admin'')' INTO occupied;
        ELSE
            EXECUTE format('SELECT EXISTS (SELECT FROM %I.%I)', relation.nspname, relation.relname) INTO occupied;
        END IF;
        IF occupied THEN
            RAISE EXCEPTION 'the fresh Umami database already contains application data';
        END IF;
    END LOOP;
END;
$guard$;

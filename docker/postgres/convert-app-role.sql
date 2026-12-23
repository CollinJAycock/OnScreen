-- One-time, optional: stop an existing Docker install's app role being a
-- Postgres superuser. New installs start that way (init-app-role.sql).
--
--   docker compose stop server worker
--   docker compose exec -T postgres psql -X -U onscreen -d onscreen < convert-app-role.sql
--   docker compose start server worker
--
-- (docs/deployment.md, "Run as an ordinary database role".)
-- Take a backup first. The role keeps its name and password, so DATABASE_URL
-- doesn't change. Postgres won't let its first superuser (which "onscreen" is
-- on these installs) become an ordinary role, so this renames that one to
-- "postgres", creates a plain "onscreen" with the same password, and hands it
-- the database and everything in it. Afterwards administer Postgres with
--   docker compose exec postgres psql -U postgres
--
-- It needs the password-less local login of the postgres image (it reconnects
-- as another role), so run it inside the container as above. The change itself
-- is one transaction: if it fails, OnScreen's role and data are as they were,
-- and it can be run again (which also removes its temporary role,
-- "onscreen_convert"). Other databases in the same Postgres that belong to
-- "onscreen" stay with the renamed superuser.

\set ON_ERROR_STOP on
\set QUIET on
\pset format unaligned
\pset tuples_only on
\set app :USER

SELECT rolsuper AS is_super, oid = 10 AS is_bootstrap, rolname = 'postgres' AS is_postgres,
       EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'postgres') AS has_postgres
FROM pg_roles WHERE rolname = current_user \gset
SELECT NOT :'is_super'::bool AS already_plain \gset
\if :already_plain
	\echo 'Nothing to do:' :app 'is already an ordinary role.'
	\quit
\endif
\if :is_postgres
	\warn 'Connect as the role OnScreen uses (psql -U onscreen), not as postgres. Nothing was changed.'
	DO $$ BEGIN RAISE EXCEPTION 'wrong role'; END $$;
\endif
SELECT NOT :'is_bootstrap'::bool AS simple \gset
\if :simple
	\warn 'This role was made a superuser by hand. As another superuser, run: ALTER ROLE' :app 'NOSUPERUSER; Nothing was changed.'
	DO $$ BEGIN RAISE EXCEPTION 'not the bootstrap superuser'; END $$;
\endif
\if :has_postgres
	\warn 'A role named postgres already exists, so this script can''t use that name. Nothing was changed.'
	DO $$ BEGIN RAISE EXCEPTION 'role postgres exists'; END $$;
\endif

DO $$
DECLARE
	n    int;
	hash text;
BEGIN
	-- Open sessions stay superuser until they end, and would hold up the
	-- ownership changes.
	SELECT count(*) INTO n FROM pg_stat_activity
	WHERE backend_type = 'client backend' AND pid <> pg_backend_pid() AND usename = current_user;
	IF n > 0 THEN
		RAISE EXCEPTION '% open connection(s) as "%"', n, current_user
			USING HINT = 'Stop the OnScreen server and workers first. Nothing was changed.';
	END IF;
	SELECT rolpassword INTO hash FROM pg_authid WHERE rolname = current_user;
	IF hash IS NULL OR hash NOT LIKE 'SCRAM-SHA-256$%' THEN
		RAISE EXCEPTION 'the password of "%" is not stored as SCRAM, so it can''t be carried over', current_user
			USING HINT = 'Set it again first: ALTER ROLE ... PASSWORD ''<the DB_PASS value>''; Nothing was changed.';
	END IF;
END $$;

-- A role can't rename itself, so do it from a temporary one. It has no
-- password and so can't be reached over the network.
SELECT 'CREATE ROLE onscreen_convert SUPERUSER LOGIN'
WHERE NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'onscreen_convert') \gexec
\connect - onscreen_convert

BEGIN;
SET LOCAL log_statement = 'none';
SET LOCAL log_min_duration_statement = -1;
SET LOCAL log_min_error_statement = 'panic';
SET LOCAL lock_timeout = '10s';
SET LOCAL client_min_messages = 'warning';
SELECT set_config('convert.app', :'app', true) \g /dev/null

DO $$
DECLARE
	app  text := current_setting('convert.app');
	hash text;
	r    record;
BEGIN
	SELECT rolpassword INTO STRICT hash FROM pg_authid WHERE rolname = app;
	EXECUTE format('ALTER ROLE %I RENAME TO postgres', app);
	ALTER ROLE postgres PASSWORD NULL;
	EXECUTE format('CREATE ROLE %I LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS PASSWORD %L', app, hash);
	EXECUTE format('ALTER DATABASE %I OWNER TO %I', current_database(), app);

	-- REASSIGN OWNED refuses the first superuser, so go object by object.
	-- Everything of ours, i.e. not Postgres's and not an extension's.
	CREATE TEMP TABLE todo ON COMMIT DROP AS
	WITH ext AS (SELECT classid, objid FROM pg_depend WHERE deptype = 'e'),
	     ns AS (SELECT oid, nspname FROM pg_namespace
	            WHERE nspname <> 'information_schema' AND nspname NOT LIKE 'pg\_%')
	SELECT 1 AS ord, format('SCHEMA %I', ns.nspname) AS obj FROM ns JOIN pg_namespace p USING (oid)
	WHERE p.nspowner = 10 AND (2615, ns.oid) NOT IN (SELECT classid, objid FROM ext)
	UNION ALL
	SELECT 2, format('%s %s', CASE c.relkind WHEN 'v' THEN 'VIEW' WHEN 'm' THEN 'MATERIALIZED VIEW'
	                 WHEN 'S' THEN 'SEQUENCE' WHEN 'f' THEN 'FOREIGN TABLE' ELSE 'TABLE' END, c.oid::regclass)
	FROM pg_class c JOIN ns ON ns.oid = c.relnamespace
	WHERE c.relowner = 10 AND c.relkind IN ('r', 'p', 'v', 'm', 'S', 'f')
	  AND (1259, c.oid) NOT IN (SELECT classid, objid FROM ext)
	  -- A column's own sequence follows its table.
	  AND NOT (c.relkind = 'S' AND EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = 1259
	           AND d.objid = c.oid AND d.refclassid = 1259 AND d.deptype IN ('a', 'i')))
	UNION ALL
	SELECT 3, format('ROUTINE %s', p.oid::regprocedure) FROM pg_proc p JOIN ns ON ns.oid = p.pronamespace
	WHERE p.proowner = 10 AND (1255, p.oid) NOT IN (SELECT classid, objid FROM ext)
	UNION ALL
	SELECT 4, format('%s %s', CASE t.typtype WHEN 'd' THEN 'DOMAIN' ELSE 'TYPE' END, t.oid::regtype)
	FROM pg_type t JOIN ns ON ns.oid = t.typnamespace LEFT JOIN pg_class c ON c.oid = t.typrelid
	WHERE t.typowner = 10 AND (t.typtype IN ('e', 'd', 'r') OR (t.typtype = 'c' AND c.relkind = 'c'))
	  AND (1247, t.oid) NOT IN (SELECT classid, objid FROM ext)
	UNION ALL
	SELECT 5, format('STATISTICS %I.%I', ns.nspname, s.stxname)
	FROM pg_statistic_ext s JOIN ns ON ns.oid = s.stxnamespace WHERE s.stxowner = 10
	UNION ALL
	SELECT 6, format('TEXT SEARCH CONFIGURATION %I.%I', ns.nspname, t.cfgname)
	FROM pg_ts_config t JOIN ns ON ns.oid = t.cfgnamespace
	WHERE t.cfgowner = 10 AND (3602, t.oid) NOT IN (SELECT classid, objid FROM ext)
	UNION ALL
	SELECT 7, format('TEXT SEARCH DICTIONARY %I.%I', ns.nspname, t.dictname)
	FROM pg_ts_dict t JOIN ns ON ns.oid = t.dictnamespace
	WHERE t.dictowner = 10 AND (3600, t.oid) NOT IN (SELECT classid, objid FROM ext);

	FOR r IN SELECT obj FROM todo ORDER BY ord, obj LOOP
		EXECUTE format('ALTER %s OWNER TO %I', r.obj, app);
	END LOOP;
END $$;
COMMIT;

\connect - postgres
DROP ROLE onscreen_convert;
\echo 'Done:' :app 'is now an ordinary role that owns this database. DATABASE_URL is unchanged.'
\echo 'Start OnScreen again. To administer Postgres: psql -U postgres, inside the container.'

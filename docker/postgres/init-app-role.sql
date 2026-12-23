-- Runs once, when the postgres image initialises an empty data directory
-- (docker-entrypoint-initdb.d), as the image's own superuser "postgres".
--
-- OnScreen connects as "onscreen", a plain role that owns the onscreen
-- database and nothing else. It used to be the image's superuser, so an SQL
-- injection or a crafted backup restored through the admin UI could have run
-- OS commands on the database host (COPY ... TO PROGRAM) or read its files.
-- Owning the database is enough for everything OnScreen does: the
-- extensions it creates (pg_trgm, pgcrypto, unaccent) are trusted ones.
--
-- An existing data directory never runs this and keeps its roles; see
-- convert-app-role.sql.

-- DB_PASS reaches psql through the environment (\getenv), not argv, and :'pw'
-- quotes it. Statement logging is off for this session so the cleartext
-- password can't land in the server log under log_statement.
\getenv pw POSTGRES_PASSWORD
SET log_statement = 'none';
SET log_min_duration_statement = -1;
SET log_min_error_statement = 'panic';

CREATE ROLE onscreen LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS
	PASSWORD :'pw';
ALTER DATABASE :"DBNAME" OWNER TO onscreen;

-- The superuser got DB_PASS too (the image requires a password), which the app
-- knows. Take it away: without a password it can't log in over the network,
-- only from inside the container, which is how you administer it:
--   docker compose exec postgres psql -U postgres
ALTER ROLE CURRENT_USER PASSWORD NULL;

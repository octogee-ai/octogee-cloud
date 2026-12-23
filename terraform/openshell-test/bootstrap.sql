-- One-time operator step via psql on a new TEST database. Set the login
-- password separately via \password. Never embed it in SQL or Terraform.
\set ON_ERROR_STOP on
BEGIN;
DO $$
BEGIN
  IF current_database() <> 'openshell_pool_test' THEN
    RAISE EXCEPTION 'Expected dedicated OpenShell TEST database';
  END IF;
END $$;
CREATE ROLE openshell_pool_app NOLOGIN NOINHERIT CONNECTION LIMIT 12;
REVOKE ALL ON DATABASE openshell_pool_test FROM PUBLIC;
REVOKE CREATE ON SCHEMA public FROM PUBLIC;
GRANT CONNECT, CREATE ON DATABASE openshell_pool_test TO openshell_pool_app;
-- NOINHERIT does not remove permissions inherited from PUBLIC. This
-- bootstrap must not revoke rights in another application database.
DO $$
BEGIN
 IF EXISTS (SELECT 1 FROM pg_database WHERE datallowconn AND NOT datistemplate
    AND datname <> current_database()
    -- Cloud SQL reserves this database for its internal administrator.
    -- Do not exempt customer databases based on the name alone.
    AND NOT (datname = 'cloudsqladmin' AND pg_get_userbyid(datdba) = 'cloudsqladmin')
    AND has_database_privilege('openshell_pool_app', oid, 'CONNECT')) THEN
    RAISE EXCEPTION 'Restrict PUBLIC connectivity to other databases before enabling the OpenShell login';
 END IF;
END $$;
ALTER ROLE openshell_pool_app LOGIN;
COMMIT;

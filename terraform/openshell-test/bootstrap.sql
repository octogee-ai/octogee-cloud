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
CREATE ROLE openshell_pool_app LOGIN NOINHERIT CONNECTION LIMIT 12;
REVOKE ALL ON DATABASE openshell_pool_test FROM PUBLIC;
REVOKE CREATE ON SCHEMA public FROM PUBLIC;
GRANT CONNECT, CREATE ON DATABASE openshell_pool_test TO openshell_pool_app;
COMMIT;

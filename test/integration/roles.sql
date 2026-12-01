CREATE ROLE desire_store_migrate LOGIN PASSWORD 'integration-migrate';
CREATE ROLE desire_store_app LOGIN PASSWORD 'integration-app';
CREATE ROLE hyperfleet LOGIN PASSWORD 'integration-api';
CREATE DATABASE hyperfleet;
REVOKE ALL ON DATABASE hyperfleet FROM PUBLIC;
GRANT CONNECT ON DATABASE hyperfleet TO hyperfleet;
CREATE DATABASE desire_store;
REVOKE ALL ON DATABASE desire_store FROM PUBLIC;
GRANT CONNECT ON DATABASE desire_store TO desire_store_migrate, desire_store_app;
GRANT TEMPORARY ON DATABASE desire_store TO desire_store_migrate;
\connect desire_store
REVOKE CREATE ON SCHEMA public FROM PUBLIC;
CREATE SCHEMA desire_store AUTHORIZATION desire_store_migrate;
GRANT USAGE ON SCHEMA desire_store TO desire_store_app;
ALTER ROLE desire_store_app IN DATABASE desire_store SET search_path TO desire_store;
ALTER DEFAULT PRIVILEGES FOR ROLE desire_store_migrate IN SCHEMA desire_store
  GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO desire_store_app;

#!/bin/sh
# Runs once, as the superuser, when the database server is first created.
# tollgate_owner owns the tables and runs migrations.
# tollgate_app serves requests. It owns nothing, so row-level security applies.
set -eu
psql -v ON_ERROR_STOP=1 -U "$POSTGRES_USER" -d postgres \
  -v owner_password="$TOLLGATE_OWNER_PASSWORD" -v app_password="$TOLLGATE_APP_PASSWORD" <<'SQL'
CREATE ROLE tollgate_owner LOGIN NOSUPERUSER NOBYPASSRLS PASSWORD :'owner_password';
CREATE ROLE tollgate_app LOGIN NOSUPERUSER NOBYPASSRLS PASSWORD :'app_password';
CREATE DATABASE tollgate OWNER tollgate_owner;
REVOKE ALL ON DATABASE tollgate FROM PUBLIC;
GRANT CONNECT ON DATABASE tollgate TO tollgate_app;
SQL

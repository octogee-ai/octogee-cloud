#!/usr/bin/env bash
# Start disposable PostgreSQL 16 with pgvector 0.8.7 on the Cloud Build network and create the restricted gateway role.
set -euo pipefail
CONTAINER="${1:?container name is required}"
docker run -d --name "$CONTAINER" --network cloudbuild \
  -e POSTGRES_USER=postgres -e POSTGRES_PASSWORD=postgres -e POSTGRES_DB=octogee_qual \
  pgvector/pgvector:0.8.7-pg16@sha256:484e838076e04939d27d3e176e91c86eea96236126023be8d3059761122e579f
for _ in $(seq 1 60); do
  docker exec "$CONTAINER" psql -h 127.0.0.1 -U postgres -d octogee_qual -c 'SELECT 1' >/dev/null 2>&1 && break
  sleep 1
done
docker exec -i "$CONTAINER" psql -h 127.0.0.1 -U postgres -d octogee_qual -v ON_ERROR_STOP=1 <<'SQL'
CREATE EXTENSION IF NOT EXISTS vector;
CREATE EXTENSION IF NOT EXISTS pg_trgm;
CREATE EXTENSION IF NOT EXISTS unaccent;
CREATE ROLE gateway_user LOGIN PASSWORD 'gateway_pass' NOSUPERUSER NOCREATEDB NOCREATEROLE;
GRANT CONNECT, CREATE ON DATABASE octogee_qual TO gateway_user;
SQL

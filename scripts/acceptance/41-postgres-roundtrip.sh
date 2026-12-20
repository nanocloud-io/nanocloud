#!/usr/bin/env bash
# B1: Postgres. Insert 1000 rows, back up now, verify, drop the table,
# Replace, count. Needs `postgresql-client` on the host.
set -uo pipefail
. "$(dirname "$0")/lib.sh"
need psql

NAME=${NAME:-acc-pg}
url() { svc_output "$NAME" url; }
sql() { psql "$(url)" -v ON_ERROR_STOP=1 -tA -c "$1"; }
seed() { sql "CREATE TABLE acc(id int PRIMARY KEY, v text); INSERT INTO acc SELECT g, md5(g::text) FROM generate_series(1,1000) g;" >/dev/null; }
rows() { sql "SELECT count(*) FROM acc"; }
drop() { sql "DROP TABLE acc" >/dev/null; }

roundtrip "$NAME" postgres

#!/usr/bin/env bash
# B2: MySQL, the same round trip. Needs `mysql-client` on the host.
set -uo pipefail
. "$(dirname "$0")/lib.sh"
need mysql

NAME=${NAME:-acc-my}
sql() {
  local u re='^mysql://([^:]+):([^@]+)@([^:/]+):([0-9]+)/(.+)$'
  u=$(svc_output "$NAME" url)
  [[ $u =~ $re ]] || fail "cannot read the connection URL"
  MYSQL_PWD=${BASH_REMATCH[2]} mysql --protocol=tcp -h "${BASH_REMATCH[3]}" -P "${BASH_REMATCH[4]}" -u "${BASH_REMATCH[1]}" -N -B "${BASH_REMATCH[5]}" -e "$1"
}
seed() { sql "CREATE TABLE acc(id INT PRIMARY KEY, v VARCHAR(40)); INSERT INTO acc SELECT n, MD5(n) FROM (WITH RECURSIVE s(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM s WHERE n<1000) SELECT n FROM s) t;"; }
rows() { sql "SELECT COUNT(*) FROM acc"; }
drop() { sql "DROP TABLE acc"; }

roundtrip "$NAME" mysql

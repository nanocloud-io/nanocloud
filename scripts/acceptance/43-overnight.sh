#!/usr/bin/env bash
# B3: the overnight run. Two steps, a night apart; the DoD is a backup nobody
# started, so a schedule set minutes ahead proves nothing.
#
#   43-overnight.sh arm     create the Postgres service if needed, put 1000 rows in,
#                           schedule it for 04:00 every night
#   43-overnight.sh check   the next morning: a good, verified backup exists whose
#                           trigger is "schedule" and which started at 04:00 +/- 1 minute
#
# Needs `postgresql-client` on the host. Leaves the table in place for the
# filming: drop it, then Replace from that backup in the UI.
set -uo pipefail
. "$(dirname "$0")/lib.sh"
need psql

NAME=${NAME:-acc-pg}
AT=${AT:-04:00}
url() { svc_output "$NAME" url; }
sql() { psql "$(url)" -v ON_ERROR_STOP=1 -tA -c "$1"; }

arm() {
  preflight
  ensure_service "$NAME" postgres
  wait_ready "$NAME"
  if [ "$(sql "SELECT to_regclass('public.acc') IS NOT NULL" 2>/dev/null)" != t ]; then
    sql "CREATE TABLE acc(id int PRIMARY KEY, v text); INSERT INTO acc SELECT g, md5(g::text) FROM generate_series(1,1000) g;" >/dev/null \
      || fail "could not seed the database"
  fi
  [ "$(sql "SELECT count(*) FROM acc")" = 1000 ] || fail "expected 1000 rows before the night"

  local f
  f=$(printf '{"enabled":true,"when":{"every":"day","at":"%s"},"destination":"this-disk","keep":{"daily":7,"weekly":4,"monthly":6},"paused":false}' "$AT" | body)
  api PUT "/backups/service/$NAME/policy" "$f" >/dev/null
  api GET /backups/policies | jq -e --arg n "service/$NAME" '.policies[] | select(.subject==$n and .enabled and (.paused|not))' >/dev/null \
    || fail "the schedule was accepted but is not listed as active"
  say "armed: $NAME backs up every night at $AT. Leave the host and the daemon running, then run: $0 check"
  echo PASS
}

check() {
  preflight
  local b st sec want d
  b=$(backups_of "$NAME" | jq -c '[.backups[] | select(.trigger=="schedule")] | sort_by(-.started_unix) | .[0] // empty')
  [ -n "$b" ] || fail "no backup with trigger \"schedule\" exists: nothing ran on its own"
  [ "$(jq -r .good <<<"$b")" = true ] || fail "the scheduled backup is not good: $b"
  [ "$(jq -r '.verify.result // empty' <<<"$b")" = verified ] || fail "the scheduled backup did not verify: $(jq -c .verify <<<"$b")"

  # Minutes since local midnight of the start, in the host's zone, against AT.
  st=$(jq -r .started_unix <<<"$b")
  sec=$(( 10#$(date -d "@$st" +%H) * 3600 + 10#$(date -d "@$st" +%M) * 60 + 10#$(date -d "@$st" +%S) ))
  want=$((10#${AT%%:*} * 3600 + 10#${AT##*:} * 60))
  d=$((sec - want)); [ $d -lt 0 ] && d=$((-d))
  [ $d -le 60 ] || fail "the backup started at $(date -d "@$st" +%H:%M:%S), not $AT +/- 1 minute"

  [ "$(sql "SELECT count(*) FROM acc")" = 1000 ] || fail "the table does not hold 1000 rows"
  say "scheduled backup $(jq -r .id <<<"$b") started $(date -d "@$st" +%H:%M:%S), verified"
  echo PASS
}

case ${1:-} in
  arm) arm ;;
  check) check ;;
  *) echo "usage: $0 arm|check" >&2; exit 2 ;;
esac

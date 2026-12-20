#!/usr/bin/env bash
# Helpers shared by the backup acceptance scripts. They run ON the Linux host
# that runs the daemon (not on a Mac), as a user that can sudo, and they print
# PASS or "FAIL <reason>" as their last line.
#
#   NC_PASSWORD       the daemon's password (printed once by `nanocloud install`)
#   NC_EXPECT_VERSION the release under test, asserted against GET /system first
#   NC_URL            default https://127.0.0.1:8080 (the daemon's self-signed cert is accepted)
#   NC_BACKUPS        where "This disk" keeps backups, default /var/lib/nano-cloud/backups
#   NC_WAIT_READY     seconds to wait for a new service to come up, default 5400 (emulated hosts are slow)

NC_URL=${NC_URL:-https://127.0.0.1:8080}
NC_BACKUPS=${NC_BACKUPS:-/var/lib/nano-cloud/backups}
NC_WAIT_READY=${NC_WAIT_READY:-5400}
JAR=$(mktemp)
KEY=""
WORK=$(mktemp -d)
trap 'rm -rf "$JAR" "$WORK"' EXIT

fail() { echo "FAIL $*"; exit 1; }
say() { echo "== $*" >&2; }

# need checks that every tool a script uses is there, before it creates anything.
need() { for t in "$@"; do command -v "$t" >/dev/null 2>&1 || fail "$t is not installed"; done; }

# body writes stdin to a file and checks it is JSON. Payloads go through files
# (--data-binary @file), never a long one-line -d, which a terminal wraps.
body() { local f="$WORK/body.$RANDOM"; cat >"$f"; jq -e . "$f" >/dev/null || fail "built a request that is not JSON: $(cat "$f")"; echo "$f"; }

# api METHOD PATH [BODYFILE] prints the reply body and fails on any status of 400 or more.
api() {
  local method=$1 path=$2 file=${3:-} out status
  out=$(mktemp -p "$WORK")
  local args=(-sk -o "$out" -w '%{http_code}' -X "$method" -b "$JAR" -H "X-Nanocloud-Key: $KEY" "$NC_URL$path")
  [ -n "$file" ] && args+=(-H 'Content-Type: application/json' --data-binary "@$file")
  status=$(curl "${args[@]}") || fail "could not reach $NC_URL"
  if [ "$status" -ge 400 ]; then fail "$method $path answered $status: $(cat "$out")"; fi
  cat "$out"
}

login() {
  [ -n "${NC_PASSWORD:-}" ] || fail "set NC_PASSWORD"
  local f out
  f=$(printf '{"password":"%s"}' "$NC_PASSWORD" | body)
  out=$(curl -sk -c "$JAR" -X POST -H 'Content-Type: application/json' --data-binary "@$f" "$NC_URL/auth/login") || fail "could not reach $NC_URL"
  KEY=$(jq -r '.key // empty' <<<"$out")
  [ -n "$KEY" ] || fail "login refused: $out"
}

# preflight proves the binary under test is the one answering. A bare
# `gh release download` can hand back the previous release, so a result from
# the wrong binary would read as a pass.
preflight() {
  need curl jq sudo sha256sum
  login
  local v
  v=$(api GET /system | jq -r .version)
  say "daemon version: $v"
  if [ -n "${NC_EXPECT_VERSION:-}" ] && [ "$v" != "$NC_EXPECT_VERSION" ]; then
    fail "the daemon is $v, not $NC_EXPECT_VERSION"
  fi
  api GET /backups >/dev/null
}

# svc reads a service and is empty for one that does not exist yet, which is
# an answer here and not a failure, so it does not go through api.
svc() { curl -sk -f -b "$JAR" -H "X-Nanocloud-Key: $KEY" "$NC_URL/services/$1" 2>/dev/null || true; }
svc_state() { svc "$1" | jq -r '.state // empty' 2>/dev/null; }
svc_output() { svc "$1" | jq -r --arg id "$2" '.outputs[]? | select(.id==$id) | .value'; }

ensure_service() {
  local name=$1 recipe=$2
  if [ -n "$(svc_state "$name")" ]; then say "reusing the service $name"; return; fi
  say "creating $recipe service $name"
  api POST /services "$(printf '{"name":"%s","recipe":"%s","size":"small"}' "$name" "$recipe" | body)" >/dev/null
}

wait_ready() {
  local name=$1 deadline=$((SECONDS + NC_WAIT_READY)) s
  while [ $SECONDS -lt $deadline ]; do
    s=$(svc_state "$name")
    case $s in
      ready) return 0 ;;
      failed) fail "service $name failed: $(svc "$name" | jq -r '.reason // "no reason given"')" ;;
    esac
    say "$name is $s"
    sleep 30
  done
  fail "service $name was not ready after ${NC_WAIT_READY}s (last state: ${s:-unknown})"
}

# wait_job ID waits for a job to end and fails unless it succeeded.
wait_job() {
  local id=$1 deadline=$((SECONDS + ${2:-1800})) j st
  while [ $SECONDS -lt $deadline ]; do
    j=$(api GET /backups/jobs | jq -c --arg id "$id" '.jobs[] | select(.id==$id)')
    st=$(jq -r '.state // empty' <<<"$j")
    case $st in
      succeeded) return 0 ;;
      failed | cancelled) fail "job $id $st: $(jq -r '.error // "no reason given"' <<<"$j")" ;;
    esac
    sleep 5
  done
  fail "job $id did not finish in time"
}

backups_of() { api GET "/backups/service/$1"; }

# roundtrip NAME RECIPE: the scenario. The caller defines seed, rows and drop
# for its database: seed puts 1000 rows in, rows prints how many there are,
# drop removes the table.
roundtrip() {
  local name=$1 recipe=$2 job id before dir mf file
  preflight
  ensure_service "$name" "$recipe"
  wait_ready "$name"

  say "putting 1000 rows in"
  seed || fail "could not seed the database"
  [ "$(rows)" = 1000 ] || fail "expected 1000 rows after seeding, found $(rows)"

  say "backing up now"
  job=$(api POST "/backups/service/$name" | jq -r .job)
  wait_job "$job"
  id=$(backups_of "$name" | jq -r '[.backups[] | select(.trigger=="manual")][0].id // empty')
  [ -n "$id" ] || fail "the backup finished but is not listed"

  local b
  b=$(backups_of "$name" | jq -c --arg id "$id" '.backups[] | select(.id==$id)')
  [ "$(jq -r .good <<<"$b")" = true ] || fail "the backup is not good: $b"
  [ "$(jq -r '.verify.result // empty' <<<"$b")" = verified ] || fail "the test restore did not verify it: $(jq -c .verify <<<"$b")"

  say "checking the files against the manifest"
  dir=$(sudo find "$NC_BACKUPS" -type d -name "$id" | head -n1)
  [ -n "$dir" ] || fail "no folder for $id under $NC_BACKUPS"
  mf="$dir/manifest.json"
  for f in manifest.json manifest.sig verify.json; do sudo test -s "$dir/$f" || fail "$f is missing or empty in $dir"; done
  file=$(sudo jq -r '.files[0].name' "$mf")
  [ "$(sudo sha256sum "$dir/$file" | cut -d' ' -f1)" = "$(sudo jq -r '.files[0].sha256' "$mf")" ] || fail "$file does not match the sha256 in its manifest"
  [ "$(sudo stat -c %a "$dir/$file")" = 600 ] || fail "$file is not mode 600"

  say "dropping the table"
  drop || fail "could not drop the table"
  [ "$(rows 2>/dev/null || echo gone)" = gone ] || fail "the table is still there after the drop"

  say "replacing the database from the backup"
  job=$(api POST "/backups/service/$name/$id/restore" "$(printf '{"mode":"replace"}' | body)" | jq -r .job)
  wait_job "$job"
  [ "$(rows)" = 1000 ] || fail "expected 1000 rows after the restore, found $(rows 2>/dev/null || echo none)"

  backups_of "$name" | jq -e '[.backups[] | select(.trigger=="before-restore")] | length >= 1' >/dev/null \
    || fail "no before-restore backup was kept"
  backups_of "$name" | jq -e '.undo != null' >/dev/null || fail "nothing was left to undo the restore"

  echo PASS
}

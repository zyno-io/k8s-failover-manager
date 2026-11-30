#!/bin/sh
# Mounted into the Job pods of the two-site Redis rehearsal profile.
set -eu

redis() {
  host=$1
  shift
  redis-cli --raw -e -h "$host" "$@"
}

require_role() {
  result=$(redis "$1" ROLE)
  [ "$(printf '%s\n' "$result" | head -1)" = "$2" ]
}

require_fenced() {
  account=$(redis "$1" ACL GETUSER app)
  printf '%s\n' "$account" | grep -qx off
  connections=$(redis "$1" CLIENT LIST)
  ! printf '%s\n' "$connections" | grep -Eq '(^| )user=app( |$)'
}

require_observer_only() {
  for command in REPLICAOF SLAVEOF; do
    # Redis reports the dry-run permission verdict in a successful response.
    verdict=$(redis "$1" ACL DRYRUN sentinel-observer "$command" NO ONE)
    if ! printf '%s\n' "$verdict" | grep -Fq 'User sentinel-observer has no permissions'; then
      echo "Sentinel write fence was not verified for $command at $1" >&2
      return 1
    fi
  done
}

wait_replica() {
  for attempt in $(seq 1 30); do
    writer_info=$(redis "$1" INFO replication | tr -d '\r')
    replica_info=$(redis "$2" INFO replication | tr -d '\r')
    writer_id=$(printf '%s\n' "$writer_info" | sed -n 's/^master_replid://p')
    replicas=$(printf '%s\n' "$writer_info" | sed -n 's/^connected_slaves://p')
    if [ -n "$writer_id" ] && [ "$replicas" = 1 ] &&
       printf '%s\n' "$replica_info" | grep -qx 'role:slave' &&
       printf '%s\n' "$replica_info" | grep -qx 'master_link_status:up' &&
       printf '%s\n' "$replica_info" | grep -qx "master_replid:$writer_id"; then
      return 0
    fi
    sleep 1
  done
  echo 'designated replica did not follow the writer' >&2
  return 1
}

checkpoint() {
  require_role "$1" master
  wait_replica "$1" "$2"
  marker=$(cat /proc/sys/kernel/random/uuid)
  result=$(printf 'SET drill:barrier %s\nWAITAOF 1 1 12000\n' "$marker" | redis "$1")
  [ "$result" = "$(printf 'OK\n1\n1')" ]
  [ "$(redis "$2" GET drill:barrier)" = "$marker" ]
  printf 'writer and designated replica fsynced marker %s\n' "$marker"
}

case "$1" in
  fence-and-drain)
    require_role "$SOURCE" master
    require_fenced "$TARGET"
    require_observer_only "$SOURCE"
    require_observer_only "$TARGET"
    wait_replica "$SOURCE" "$TARGET"
    redis "$SOURCE" ACL SETUSER app off
    redis "$SOURCE" ACL SAVE
    redis "$SOURCE" CLIENT KILL USER app
    require_fenced "$SOURCE"
    checkpoint "$SOURCE" "$TARGET"
    ;;
  promote)
    require_role "$SOURCE" master
    require_fenced "$SOURCE"
    require_fenced "$TARGET"
    wait_replica "$SOURCE" "$TARGET"
    marker=$(redis "$SOURCE" GET drill:barrier)
    [ -n "$marker" ] && [ "$(redis "$TARGET" GET drill:barrier)" = "$marker" ]
    redis "$TARGET" REPLICAOF NO ONE
    redis "$TARGET" CONFIG REWRITE
    require_role "$TARGET" master
    ;;
  rejoin-and-admit)
    require_role "$TARGET" master
    require_fenced "$SOURCE"
    redis "$SOURCE" REPLICAOF "$TARGET" 6379
    redis "$SOURCE" CONFIG REWRITE
    checkpoint "$TARGET" "$SOURCE"
    redis "$TARGET" ACL SETUSER app on
    redis "$TARGET" ACL SAVE
    ;;
  verify)
    expected=$(printf '%s\n6379' "$TARGET")
    sentinel_report=
    for attempt in $(seq 1 20); do
      if sentinel_report=$(REDISCLI_AUTH=$SENTINEL_PASSWORD redis-cli --raw -e -h "$ALIAS" -p 26379 SENTINEL GET-MASTER-ADDR-BY-NAME drill) &&
         [ "$sentinel_report" = "$expected" ]; then
        break
      fi
      sleep 1
    done
    [ "$sentinel_report" = "$expected" ]
    require_role "$TARGET" master
    require_role "$SOURCE" slave
    require_fenced "$SOURCE"
    if result=$(redis "$SOURCE" SET drill:rejected 'unexpected' 2>&1); then
      echo 'old writer accepted a write' >&2
      exit 1
    fi
    printf '%s\n' "$result" | grep -q READONLY
    REDISCLI_AUTH=$APP_PASSWORD redis-cli --raw -e -h "$TARGET" --user app SET drill:published verified
    ;;
  *)
    echo "unknown Redis handoff step: $1" >&2
    exit 2
    ;;
esac

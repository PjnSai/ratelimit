#!/bin/sh
# Redis takes its password from a config file written here, so it never shows
# on the command line, in the environment or in docker inspect (ADR-24).
set -eu
umask 077

pw=$(cat /run/secrets/redis_password)
# The password goes into a config line, so only letters and digits are allowed.
case "$pw" in
  *[!A-Za-z0-9]* | "")
    echo "redis_password must be letters and digits only" >&2
    exit 1
    ;;
esac
if [ "${#pw}" -lt 16 ]; then
  echo "redis_password must be at least 16 characters" >&2
  exit 1
fi

printf 'requirepass %s\n' "$pw" > /tmp/redis.conf
unset pw

# Counters only matter for one window, so nothing is written to disk. Every key
# has an expiry, so when memory is full Redis drops the keys closest to
# expiring instead of refusing writes.
exec redis-server /tmp/redis.conf \
  --save "" \
  --appendonly no \
  --maxmemory 64mb \
  --maxmemory-policy volatile-ttl

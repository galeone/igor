#!/usr/bin/env bash
# The tests, with the race detector, on a PostgreSQL in Docker that nothing else uses.
# Arguments go to go test.
#
#   ci/test.sh -run TestCTE -v
#   PG_IMAGE=postgres:14 ci/test.sh
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/.."

PG_IMAGE=${PG_IMAGE:-postgres:18}
name=igor-test-$$
trap 'docker rm -f "$name" >/dev/null 2>&1 || true' EXIT
# a random port of localhost: never the PostgreSQL of the computer
docker run -d --rm --name "$name" -e POSTGRES_PASSWORD=igor -e POSTGRES_USER=igor -e POSTGRES_DB=igor \
    -p 127.0.0.1::5432 "$PG_IMAGE" >/dev/null
for _ in $(seq 60); do
    # over TCP: during its setup the server answers only on the socket
    docker exec "$name" pg_isready -h 127.0.0.1 -U igor -q 2>/dev/null && break
    sleep 1
done
port=$(docker port "$name" 5432/tcp | head -n 1)
export POSTGRES_HOST=127.0.0.1 PGPORT=${port##*:}
go test -race -count=1 "$@" ./...

#!/bin/bash
# lab.sh clickstack: the ClickStack local image (clickhouse/clickstack-local) without its own
# ClickHouse and OTel collector. HyperDX (no login, local mode) and its MongoDB only; it reads
# the lab ClickHouse on ctl as the lab-only read-only user clickstack. Sources: sources.json.
export IS_LOCAL_APP_MODE="DANGEROUSLY_is_local_app_mode💀"
export HYPERDX_LOG_LEVEL="error"
export SERVER_URL="http://127.0.0.1:${HYPERDX_API_PORT:-8000}"
export FRONTEND_URL="${FRONTEND_URL:-http://localhost:8080}"
export OPAMP_PORT=4320
export OPAMP_SERVER_URL="http://127.0.0.1:${OPAMP_PORT}"
export MONGO_URI="mongodb://db:27017/hyperdx"
export HYPERDX_IMAGE="all-in-one-noauth"
export EXPRESS_SESSION_SECRET="${EXPRESS_SESSION_SECRET:-lab}"
export NEXT_TELEMETRY_DISABLED="1"
export DEFAULT_CONNECTIONS="${DEFAULT_CONNECTIONS:?}"
export DEFAULT_SOURCES="$(cat /lab/sources.json)"
echo "127.0.0.1      db" >> /etc/hosts
mongod --quiet --dbpath /data/db > /var/log/mongod.log 2>&1 &
node /etc/local/refresh-env.js
./node_modules/.bin/concurrently "--kill-others-on-fail" "--names=API,APP" \
  "PORT=8000 HYPERDX_APP_PORT=8080 ./packages/api/bin/hyperdx api" \
  "cd ./packages/app/packages/app && HOSTNAME=0.0.0.0 HYPERDX_API_PORT=8000 PORT=8080 node server.js" \
  > /var/log/app.log 2>&1 &
echo "HyperDX: $FRONTEND_URL"
wait -n
exit $?

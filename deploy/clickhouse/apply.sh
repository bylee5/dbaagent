#!/bin/sh
# Apply the log analysis schema to ClickHouse (docs/log-collection.md 6.1, 6.5).
#
#   apply.sh schema            env databases (prod, stg, dev), dba_logs_global, dba_logs_all views
#   apply.sh accounts          relay, ingest_collector, events, reader
#                              passwords from CH_PW_RELAY, CH_PW_COLLECTOR, CH_PW_EVENTS, CH_PW_READER
#   apply.sh direct <env>      ingest_<env> for agents set to sink "direct" (CH_PW_INGEST)
#
# clickhouse-client options come from CH_CLIENT (default "clickhouse-client"),
# e.g. CH_CLIENT="clickhouse-client --host ch.internal --secure --user admin".
# Passwords are passed on stdin only; nothing is written to disk.
set -eu

here=$(cd "$(dirname "$0")" && pwd)
client=${CH_CLIENT:-clickhouse-client}
envs=${CH_ENVS:-"prod stg dev"}

run() { $client --multiquery; }

need() {
	eval "v=\${$1:-}"
	if [ -z "$v" ]; then
		echo "apply.sh: $1 is not set" >&2
		exit 2
	fi
}

# fill replaces placeholder $1 with the value of environment variable $2,
# literally (no regex, no & expansion) and without putting it in argv.
fill() {
	PH="$1" VN="$2" awk 'BEGIN { ph = ENVIRON["PH"]; val = ENVIRON[ENVIRON["VN"]] }
	{
		out = ""; s = $0
		while ((i = index(s, ph)) > 0) { out = out substr(s, 1, i - 1) val; s = substr(s, i + length(ph)) }
		print out s
	}'
}

case "${1:-}" in
schema)
	for e in $envs; do
		sed "s/__ENV__/$e/g" "$here/schema.sql" | run
		echo "applied schema to dba_logs_$e"
	done
	run <"$here/global.sql"
	echo "applied schema to dba_logs_global"
	run <"$here/all.sql"
	echo "applied views to dba_logs_all"
	;;
accounts)
	need CH_PW_RELAY
	need CH_PW_COLLECTOR
	need CH_PW_EVENTS
	need CH_PW_READER
	fill __PW_RELAY__ CH_PW_RELAY <"$here/accounts.sql" |
		fill __PW_COLLECTOR__ CH_PW_COLLECTOR |
		fill __PW_EVENTS__ CH_PW_EVENTS |
		fill __PW_READER__ CH_PW_READER | run
	echo "applied accounts"
	;;
direct)
	e=${2:?usage: apply.sh direct <env>}
	need CH_PW_INGEST
	sed "s/__ENV__/$e/g" "$here/accounts_direct.sql" | fill __PW_INGEST__ CH_PW_INGEST | run
	echo "applied ingest_$e"
	;;
*)
	sed -n '2,12p' "$0"
	exit 2
	;;
esac

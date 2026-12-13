#!/bin/sh
set -e

# Automatically provision SQLite schema if FLOW_API_DSN targets a SQLite database
if [ -n "$FLOW_API_DSN" ] && [ -f "/app/docker/init/sqlite-init.sql" ]; then
    DB_PATH=""
    case "$FLOW_API_DSN" in
        sqlite://*)
            DB_PATH="${FLOW_API_DSN#sqlite://}"
            ;;
        sqlite3://*)
            DB_PATH="${FLOW_API_DSN#sqlite3://}"
            ;;
        sql://sqlite@*)
            DB_PATH="${FLOW_API_DSN#sql://sqlite@}"
            ;;
        db://sqlite@*)
            DB_PATH="${FLOW_API_DSN#db://sqlite@}"
            ;;
        *.db|*.sqlite|*.sqlite3)
            DB_PATH="$FLOW_API_DSN"
            ;;
    esac

    if [ -n "$DB_PATH" ] && [ "$DB_PATH" != ":memory:" ]; then
        mkdir -p "$(dirname "$DB_PATH")"
        echo "[entrypoint] Ensuring SQLite schema is initialized in $DB_PATH..."
        if [ -x /app/go-flowAPI ]; then
            if [ -n "${FLOW_TABLES_CONFIG:-}" ]; then
                /app/go-flowAPI -tables-config "$FLOW_TABLES_CONFIG" -print-ddl sqlite | sqlite3 "$DB_PATH"
            else
                /app/go-flowAPI -print-ddl sqlite | sqlite3 "$DB_PATH"
            fi
        else
            sqlite3 "$DB_PATH" < /app/docker/init/sqlite-init.sql
        fi
    fi
fi

export FLOW_API_DATA_DIR="${FLOW_API_DATA_DIR:-/var/lib/go-flow-api/jobs}"
mkdir -p "${FLOW_API_DATA_DIR}" 2>/dev/null || true
export DOTNET_SKIP_FIRST_TIME_EXPERIENCE="${DOTNET_SKIP_FIRST_TIME_EXPERIENCE:-1}"
export DOTNET_NOLOGO="${DOTNET_NOLOGO:-1}"
export DOTNET_CLI_TELEMETRY_OPTOUT="${DOTNET_CLI_TELEMETRY_OPTOUT:-1}"
if [ -z "${HOME:-}" ] || [ "${HOME}" = "/" ]; then
    mkdir -p /tmp/flow-dotnet
    export HOME="/tmp/flow-dotnet"
fi

exec /app/go-flowAPI "$@"

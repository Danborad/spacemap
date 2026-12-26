#!/bin/sh
CONF=/etc/config/qpkg.conf
[ -f "$CONF" ] || CONF=/mnt/HDA_ROOT/.config/qpkg.conf
QPKG_NAME="SpaceMap"
QPKG_ROOT=$(/sbin/getcfg "$QPKG_NAME" Install_Path -f "$CONF" 2>/dev/null || true)
if [ -z "$QPKG_ROOT" ]; then
    QPKG_ROOT="$(cd "$(dirname "$0")" && pwd)"
fi

PID_FILE="${QPKG_ROOT}/data/spacemap.pid"
LOG_FILE="${QPKG_ROOT}/data/spacemap.log"
APP_BIN="${QPKG_ROOT}/spacemap"

mkdir -p "${QPKG_ROOT}/data"
chmod +x "${APP_BIN}" 2>/dev/null || true

is_running() {
    if [ -f "$PID_FILE" ]; then
        PID=$(cat "$PID_FILE" 2>/dev/null)
        case "$PID" in ''|*[!0-9]*|0|1) return 1 ;; esac
        kill -0 "$PID" 2>/dev/null || return 1
        # A stale PID can belong to a different service after a reboot.
        [ "/proc/$PID/exe" -ef "$APP_BIN" ] && return 0
    fi
    return 1
}

case "$1" in
    start)
        ENABLED=$(/sbin/getcfg "$QPKG_NAME" Enable -u -d TRUE -f "$CONF" 2>/dev/null || echo "TRUE")
        if [ "$ENABLED" != "TRUE" ]; then
            echo "$QPKG_NAME is disabled."
            exit 0
        fi
        # 固件更新可能重置桌面图标目录。图标恢复失败不应阻止服务启动。
        /bin/sh "${QPKG_ROOT}/install-icons.sh" /home/httpd/RSS/images || echo "SpaceMap: unable to refresh desktop icons" >&2
        if is_running; then
            echo "$QPKG_NAME is already running."
            exit 0
        fi
        export PORT=7080
        export DATA_DIR="${QPKG_ROOT}/data"
        # SQLite sorts can exceed the QTS system volume during an upgrade.
        # Set this before exec so the embedded SQLite runtime inherits it.
        export SQLITE_TMPDIR="${DATA_DIR}/sqlite-tmp"
        (umask 077 && mkdir -p "$SQLITE_TMPDIR") || exit 1
        if command -v nohup >/dev/null 2>&1; then
            nohup "${APP_BIN}" >> "${LOG_FILE}" 2>&1 </dev/null &
            APP_PID=$!
        elif command -v setsid >/dev/null 2>&1; then
            setsid "${APP_BIN}" >> "${LOG_FILE}" 2>&1 </dev/null &
            APP_PID=$!
        else
            "${APP_BIN}" >> "${LOG_FILE}" 2>&1 </dev/null &
            APP_PID=$!
        fi
        echo "${APP_PID}" > "${PID_FILE}"
        sleep 1
        if ! is_running; then
            rm -f "$PID_FILE"
            LAST_ERR=$(tail -n 1 "${LOG_FILE}" 2>/dev/null || echo "process exited")
            [ -x /sbin/log_tool ] && /sbin/log_tool -t2 -uSystem -p127.0.0.1 -mlocalhost -a "[SpaceMap] Failed to start on port 7080: ${LAST_ERR}" 2>/dev/null || true
            exit 1
        fi
        ;;
    stop)
        if is_running; then
            PID=$(cat "$PID_FILE")
            kill "$PID" 2>/dev/null || true
            sleep 1
            if is_running; then
                kill -9 "$PID" 2>/dev/null || true
            fi
        fi
        rm -f "$PID_FILE"
        ;;
    restart)
        "$0" stop
        sleep 1
        "$0" start
        ;;
    status)
        if is_running; then
            echo "$QPKG_NAME is running."
            exit 0
        else
            echo "$QPKG_NAME is stopped."
            exit 1
        fi
        ;;
    *)
        echo "Usage: $0 {start|stop|restart|status}"
        exit 1
        ;;
esac

exit 0

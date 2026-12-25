#!/bin/sh
# AirMon service & watchdog manager for ASUSWRT / Asuswrt-Merlin routers
# Designed for zero runtime Flash wear: binary/config on /jffs, live RAM data in /tmp.

PATH="/usr/sbin:/usr/bin:/sbin:/bin:$PATH"
BASE_DIR="/jffs/airmon"
BIN="$BASE_DIR/airmon"
CONF="$BASE_DIR/config.json"
DATA_DIR="/tmp/airmon-data"
PID_FILE="/tmp/airmon.pid"
LOG_FILE="/tmp/airmon.log"
CRON_ID="airmon_watchdog"
SCRIPT_PATH="$BASE_DIR/airmon.sh"

export GOMEMLIMIT=32MiB
export GOGC=50

is_running() {
	[ -f "$PID_FILE" ] || return 1
	pid="$(cat "$PID_FILE" 2>/dev/null)"
	case "$pid" in
		''|*[!0-9]*) return 1 ;;
	esac
	[ -d "/proc/$pid" ] || return 1
	grep -q "airmon" "/proc/$pid/cmdline" 2>/dev/null || return 1
	echo "$pid"
	return 0
}

trim_log() {
	if [ -f "$LOG_FILE" ]; then
		sz="$(wc -c <"$LOG_FILE" 2>/dev/null || echo 0)"
		if [ "$sz" -gt 262144 ]; then
			tail -c 65536 "$LOG_FILE" >"$LOG_FILE.tmp" 2>/dev/null && mv -f "$LOG_FILE.tmp" "$LOG_FILE"
		fi
	fi
}

CRON_BIN="/usr/sbin/cru"

has_cru() {
	[ -x "$CRON_BIN" ] || CRON_BIN="$(which cru 2>/dev/null || true)"
	[ -n "$CRON_BIN" ] && [ -x "$CRON_BIN" ]
}

install_cron() {
	if has_cru; then
		"$CRON_BIN" a "$CRON_ID" "* * * * * $SCRIPT_PATH watchdog"
	fi
}

remove_cron() {
	if has_cru; then
		"$CRON_BIN" d "$CRON_ID" >/dev/null 2>&1 || true
	fi
}

start_airmon() {
	if pid="$(is_running)"; then
		install_cron
		echo "airmon already running (pid=$pid)"
		return 0
	fi
	[ -x "$BIN" ] || { echo "missing executable: $BIN"; return 1; }
	[ -f "$CONF" ] || { echo "missing config: $CONF"; return 1; }

	mkdir -p "$DATA_DIR"
	trim_log

	trap '' HUP
	if which nohup >/dev/null 2>&1; then
		nohup "$BIN" --config "$CONF" --no-tray >>"$LOG_FILE" 2>&1 </dev/null &
	else
		(
			trap '' HUP
			exec "$BIN" --config "$CONF" --no-tray >>"$LOG_FILE" 2>&1 </dev/null
		) &
	fi
	pid=$!
	echo "$pid" >"$PID_FILE"
	sleep 1

	if kill -0 "$pid" 2>/dev/null; then
		install_cron
		echo "airmon started (pid=$pid)"
		return 0
	fi
	rm -f "$PID_FILE"
	echo "airmon failed to stay up, check $LOG_FILE"
	return 1
}

stop_airmon() {
	remove_cron
	if pid="$(is_running)"; then
		kill -TERM "$pid" 2>/dev/null || true
		i=0
		while [ "$i" -lt 10 ]; do
			if ! kill -0 "$pid" 2>/dev/null; then
				break
			fi
			sleep 1
			i=$((i + 1))
		done
		if kill -0 "$pid" 2>/dev/null; then
			kill -KILL "$pid" 2>/dev/null || true
		fi
		rm -f "$PID_FILE"
		echo "airmon stopped (pid=$pid)"
	else
		rm -f "$PID_FILE"
		echo "airmon not running"
	fi
}

status_airmon() {
	if pid="$(is_running)"; then
		rss="$(grep '^VmRSS:' "/proc/$pid/status" 2>/dev/null | awk '{print $2, $3}')"
		data_kb="$(du -sk "$DATA_DIR" 2>/dev/null | awk '{print $1}')"
		echo "running pid=$pid VmRSS=${rss:-unknown} tmp_data=${data_kb:-0}KB"
		return 0
	fi
	echo "stopped"
	return 1
}

watchdog_airmon() {
	if ! is_running >/dev/null; then
		echo "$(date '+%Y-%m-%d %H:%M:%S') watchdog: restarting airmon" >>"$LOG_FILE"
		start_airmon >/dev/null
	fi
}

case "${1:-status}" in
	start)    start_airmon ;;
	stop)     stop_airmon ;;
	restart)  stop_airmon; sleep 1; start_airmon ;;
	status)   status_airmon ;;
	watchdog) watchdog_airmon ;;
	*)
		echo "Usage: $0 {start|stop|restart|status|watchdog}"
		exit 2
		;;
esac

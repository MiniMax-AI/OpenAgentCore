#!/usr/bin/env bash
set -euo pipefail

INSTALL_DIR="$(cd "$(dirname "$0")/.." && pwd)"
CONFIG_FILE="${OAC_CONFIG_FILE:-$INSTALL_DIR/config.env}"

if [ -f "$CONFIG_FILE" ]; then
  set -a
  # shellcheck disable=SC1090
  . "$CONFIG_FILE"
  set +a
fi

DATA_DIR="${OAC_DATA_DIR:-$INSTALL_DIR/data}"
PID_FILE="${OAC_PID_FILE:-$DATA_DIR/oac-server.pid}"
LOG_FILE="${OAC_LOG_FILE:-$DATA_DIR/oac-server.log}"
BIN_PATH="${OAC_SERVER_BIN:-$INSTALL_DIR/bin/oac-server}"
CONSOLE_DIR="${OAC_CONSOLE_DIR:-$INSTALL_DIR/console}"
HARNESS_MANIFEST="${OAC_HARNESS_MANIFEST:-$INSTALL_DIR/harnesses/harnesses.json}"
DEFAULT_HARNESS="${OAC_DEFAULT_HARNESS:-builtin}"
SANDBOX_PROVIDER="${OAC_SANDBOX_PROVIDER:-microsandbox}"
MSB_HOME_DIR="${OAC_MSB_HOME:-$INSTALL_DIR/msb-home}"
MSB_IMAGE="${OAC_MSB_IMAGE:-node:22-bookworm-slim}"
OAC_ADDR="${OAC_ADDR:-:8080}"
OAC_RPC_ADDR="${OAC_RPC_ADDR:-127.0.0.1:8081}"
OAC_WORKER_ADDR="${OAC_WORKER_ADDR:-:8082}"
OAC_NODE_BIN="${OAC_NODE_BIN:-$(command -v node || true)}"

mkdir -p "$DATA_DIR" "$(dirname "$PID_FILE")" "$(dirname "$LOG_FILE")"

health_url() {
  if [ -n "${OAC_HEALTH_URL:-}" ]; then
    printf '%s' "$OAC_HEALTH_URL"
    return
  fi
  local host_port="$OAC_ADDR"
  if [[ "$host_port" == :* ]]; then
    host_port="127.0.0.1${host_port}"
  elif [[ "$host_port" == 0.0.0.0:* ]]; then
    host_port="127.0.0.1:${host_port#0.0.0.0:}"
  fi
  printf 'http://%s/healthz' "$host_port"
}

check_health() {
  local url
  url="$(health_url)"
  if command -v curl >/dev/null 2>&1; then
    curl -fsS --noproxy '*' --max-time 2 "$url" >/dev/null 2>&1
    return $?
  fi
  if [ -n "$OAC_NODE_BIN" ] && [ -x "$OAC_NODE_BIN" ]; then
    NO_PROXY="*" no_proxy="*" "$OAC_NODE_BIN" -e "fetch(process.argv[1]).then(r=>process.exit(r.ok?0:1)).catch(()=>process.exit(1))" "$url"
    return $?
  fi
  return 1
}

read_pid() {
  if [ ! -f "$PID_FILE" ]; then
    return 1
  fi
  local pid
  pid="$(tr -d '[:space:]' < "$PID_FILE" 2>/dev/null || true)"
  if [ -z "$pid" ] || ! [[ "$pid" =~ ^[0-9]+$ ]] || [ "$pid" -le 0 ]; then
    rm -f "$PID_FILE"
    return 1
  fi
  if ! kill -0 "$pid" 2>/dev/null; then
    rm -f "$PID_FILE"
    return 1
  fi
  printf '%s' "$pid"
}

cmd_start() {
  local existing
  if existing="$(read_pid)"; then
    echo "oac-server already running (pid=$existing)"
    return 0
  fi

  if [ -z "${OAC_MYSQL_DSN:-}" ]; then
    echo "OAC_MYSQL_DSN must be set in $CONFIG_FILE or environment" >&2
    exit 1
  fi

  export OAC_DATA_DIR="$DATA_DIR"
  export OAC_CONSOLE_DIR="$CONSOLE_DIR"
  if [ -n "$OAC_NODE_BIN" ]; then
    export OAC_NODE_BIN
  fi

  if [ "$SANDBOX_PROVIDER" = "microsandbox" ]; then
    export MSB_HOME="$MSB_HOME_DIR"
    export LD_LIBRARY_PATH="${MSB_HOME_DIR}/lib${LD_LIBRARY_PATH:+:${LD_LIBRARY_PATH}}"
  fi

  for h in 127.0.0.1 localhost HOST_GATEWAY; do
    case ",${NO_PROXY:-}," in *",$h,"*) ;; *) export NO_PROXY="${NO_PROXY:+${NO_PROXY},}$h" ;; esac
    case ",${no_proxy:-}," in *",$h,"*) ;; *) export no_proxy="${no_proxy:+${no_proxy},}$h" ;; esac
  done

  local args=(
    -addr "$OAC_ADDR"
    -rpc-addr "$OAC_RPC_ADDR"
    -worker-addr "$OAC_WORKER_ADDR"
    -data-dir "$DATA_DIR"
    -console-dir "$CONSOLE_DIR"
    -harness-manifest "$HARNESS_MANIFEST"
    -default-harness "$DEFAULT_HARNESS"
    -sandbox-provider "$SANDBOX_PROVIDER"
  )
  if [ -n "${OAC_WORKER_PUBLIC_URL:-}" ]; then
    args+=(-worker-public-url "$OAC_WORKER_PUBLIC_URL")
  fi
  if [ -n "$OAC_NODE_BIN" ]; then
    args+=(-node-bin "$OAC_NODE_BIN")
  fi
  if [ "$SANDBOX_PROVIDER" = "microsandbox" ]; then
    args+=(-msb-home "$MSB_HOME_DIR" -msb-image "$MSB_IMAGE")
    if [ -n "${OAC_MSB_PROXY:-}" ]; then
      args+=(-msb-proxy "$OAC_MSB_PROXY")
    fi
  fi

  nohup "$BIN_PATH" "${args[@]}" >> "$LOG_FILE" 2>&1 &
  local pid=$!
  echo "$pid" > "$PID_FILE"

  for _ in $(seq 1 200); do
    if ! kill -0 "$pid" 2>/dev/null; then
      rm -f "$PID_FILE"
      echo "oac-server exited before becoming healthy; recent logs:" >&2
      tail -n 60 "$LOG_FILE" >&2 || true
      exit 1
    fi
    if check_health; then
      echo "oac-server started (pid=$pid addr=$OAC_ADDR)"
      return 0
    fi
    sleep 0.1
  done

  echo "oac-server health check timed out ($(health_url)); recent logs:" >&2
  tail -n 60 "$LOG_FILE" >&2 || true
  exit 1
}

cmd_stop() {
  local pid
  if ! pid="$(read_pid)"; then
    echo "oac-server is not running"
    return 0
  fi
  kill -TERM "$pid" 2>/dev/null || true
  for _ in $(seq 1 56); do
    if ! kill -0 "$pid" 2>/dev/null; then
      rm -f "$PID_FILE"
      echo "oac-server stopped (pid=$pid)"
      return 0
    fi
    sleep 0.5
  done
  echo "oac-server did not exit within 28s, sending SIGKILL (pid=$pid)" >&2
  kill -KILL "$pid" 2>/dev/null || true
  rm -f "$PID_FILE"
}

cmd_status() {
  local pid
  if pid="$(read_pid)"; then
    echo "running pid=$pid addr=$OAC_ADDR provider=$SANDBOX_PROVIDER"
    return 0
  fi
  echo "stopped"
  return 1
}

cmd_health() {
  if check_health; then
    echo "healthy ($(health_url))"
    return 0
  fi
  echo "unhealthy ($(health_url))" >&2
  return 1
}

cmd_logs() {
  if [ -f "$LOG_FILE" ]; then
    tail -n "${1:-100}" "$LOG_FILE"
  else
    echo "no log file at $LOG_FILE"
  fi
}

case "${1:-}" in
  start) cmd_start ;;
  stop) cmd_stop ;;
  restart) cmd_stop; cmd_start ;;
  status) cmd_status ;;
  health) cmd_health ;;
  logs) cmd_logs "${2:-100}" ;;
  *)
    echo "Usage: $0 {start|stop|restart|status|health|logs [N]}" >&2
    exit 2
    ;;
esac

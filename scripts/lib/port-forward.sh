#!/usr/bin/env bash

PORT_FORWARD_PID=""

# Forward a service to a free local port and set PORT_FORWARD_URL.
start_port_forward() {
  local service="$1" port="$2" log local_port="" alive=true
  log="$(mktemp)"
  kubectl port-forward --address 127.0.0.1 -n "$K8S_NAMESPACE" --context "$K8S_CONTEXT" \
    "svc/$service" "0:$port" >"$log" 2>&1 &
  PORT_FORWARD_PID=$!
  for _ in $(seq 1 60); do
    kill -0 "$PORT_FORWARD_PID" 2>/dev/null || alive=false
    local_port="$(sed -nE 's/.*127\.0\.0\.1:([0-9]+).*/\1/p' "$log" | head -1)"
    [[ -z "$local_port" ]] && $alive || break
    sleep 0.5
  done
  [[ -n "$local_port" ]] || cat "$log" >&2
  rm -f "$log"
  if [[ -z "$local_port" ]]; then
    stop_port_forward
    return 1
  fi
  PORT_FORWARD_URL="http://127.0.0.1:$local_port"
}

stop_port_forward() {
  [[ -n "$PORT_FORWARD_PID" ]] || return 0
  kill "$PORT_FORWARD_PID" 2>/dev/null || true
  wait "$PORT_FORWARD_PID" 2>/dev/null || true
  PORT_FORWARD_PID=""
}

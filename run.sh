#!/usr/bin/env bash
set -euo pipefail

BROKER_BASE="${1:-http://localhost:8081}"
NAMESPACE="${2:-default}"
RUNS="${3:-100}"
CLIENT_LOG="${4:-client_cold_timings.jsonl}"

run_one() {
  local runtime="$1"
  local path="$2"
  local iter="$3"
  local url="${BROKER_BASE}${path}"

  # Ensure no leftover benchmark pods exist before starting a cold-start trial
  kubectl delete pods -n "$NAMESPACE" -l app=benchmark-app --ignore-not-found --wait=true >/dev/null

  local start_ns end_ns elapsed_ms http_code ts bytes_in
  bytes_in=0
  start_ns=$(date +%s%N)
  http_code=$(curl -sS -o /dev/null -w "%{http_code}" "$url")
  end_ns=$(date +%s%N)

  elapsed_ms=$(awk "BEGIN { printf \"%.3f\", ($end_ns - $start_ns) / 1000000 }")
  ts=$(date -u +"%Y-%m-%dT%H:%M:%S.%9NZ")

  # Emit JSONL compatible with broker_timings.jsonl and k3s_direct_timings.jsonl
  printf '{"timestamp":"%s","method":"GET","path":"%s","bytes_in":%d,"runtime":"%s","start_mode":"cold","run":%d,"status":%s,"client_ms":%s,"duration_ms":%s}\n' \
    "$ts" "$path" "$bytes_in" "$runtime" "$iter" "$http_code" "$elapsed_ms" "$elapsed_ms" | tee -a "$CLIENT_LOG"

  # Clean up the cold-started pod after the request completes
  kubectl delete pods -n "$NAMESPACE" -l app=benchmark-app --ignore-not-found --wait=true >/dev/null
}

for i in $(seq 1 "$RUNS"); do
  run_one "spin" "/hello" "$i"
  run_one "runc" "/hello?heavy=true" "$i"
done

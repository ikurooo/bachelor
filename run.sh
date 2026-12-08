#!/usr/bin/env bash
# Client-side benchmark through the SmartBroker.
#
# Routing policy (proxy): ready runc pod exists -> runc; heavy request -> runc (cold start);
# otherwise -> fresh Wasm instance in the warm Spin host.
#
# RUNC_MODE=cold: runc pods are deleted after every heavy request, so light requests hit Spin
#                 and every heavy request cold-starts a runc pod.
# RUNC_MODE=warm: one runc pod is kept alive, so with -prefer-warm-runc (default) *all*
#                 requests are served by runc.
#
# The runtime/start mode actually used is taken from the proxy's X-Smart-* response headers.
#
# Usage: ./run.sh [BROKER_BASE] [NAMESPACE] [RUNS] [CLIENT_LOG] [RUNC_MODE]
set -euo pipefail

BROKER_BASE="${1:-http://localhost:8081}"
NAMESPACE="${2:-default}"
RUNS="${3:-100}"
CLIENT_LOG="${4:-client_timings.jsonl}"
RUNC_MODE="${5:-cold}"

case "$RUNC_MODE" in
  cold|warm) ;;
  *) echo "RUNC_MODE must be cold or warm, got: $RUNC_MODE" >&2; exit 2 ;;
esac

COLD_SELECTOR="app=benchmark-app,role=cold"
HDR_FILE=$(mktemp)
trap 'rm -f "$HDR_FILE"' EXIT

cleanup_cold() {
  kubectl delete pods -n "$NAMESPACE" -l "$COLD_SELECTOR" --ignore-not-found --wait=true >/dev/null
}

header() {
  grep -i "^$1:" "$HDR_FILE" | tail -n1 | cut -d' ' -f2- | tr -d '\r' || true
}

run_one() {
  local kind="$1" path="$2" iter="$3"
  local out http_code time_total elapsed_ms ts runtime start_mode

  # curl's own timer excludes process spawn overhead
  out=$(curl -sS -o /dev/null -D "$HDR_FILE" -w "%{http_code} %{time_total}" "${BROKER_BASE}${path}" || echo "000 0")
  http_code="${out%% *}"
  time_total="${out##* }"
  elapsed_ms=$(awk "BEGIN { printf \"%.3f\", $time_total * 1000 }")
  ts=$(date -u +"%Y-%m-%dT%H:%M:%S.%9NZ")
  runtime=$(header x-smart-runtime)
  start_mode=$(header x-smart-start-mode)

  printf '{"timestamp":"%s","method":"GET","path":"%s","bytes_in":0,"request":"%s","runtime":"%s","start_mode":"%s","runc_mode":"%s","run":%d,"status":%s,"duration_ms":%s}\n' \
    "$ts" "$path" "$kind" "${runtime:-unknown}" "${start_mode:-unknown}" "$RUNC_MODE" "$iter" "$http_code" "$elapsed_ms" | tee -a "$CLIENT_LOG"
}

# Remove leftover cold pods (incl. old unlabelled ones), but keep the Spin host(s).
kubectl delete pods -n "$NAMESPACE" -l 'app=benchmark-app,role!=spin-host' --ignore-not-found --wait=true >/dev/null

echo "Waiting for the warm Spin host to serve traffic..." >&2
for _ in $(seq 1 60); do
  [ "$(curl -s -o /dev/null -w '%{http_code}' "${BROKER_BASE}/hello")" = "200" ] && break
  sleep 1
done
for _ in $(seq 1 10); do curl -s -o /dev/null "${BROKER_BASE}/hello"; done  # warm-up, not logged

if [ "$RUNC_MODE" = "warm" ]; then
  echo "Starting a runc pod for warm measurements..." >&2
  for _ in $(seq 1 10); do curl -s -o /dev/null "${BROKER_BASE}/hello?heavy=true"; done  # cold start + warm-up, not logged
fi

for i in $(seq 1 "$RUNS"); do
  run_one "light" "/hello" "$i"
  run_one "heavy" "/hello?heavy=true" "$i"

  # Remove the runc pod so the next light request is not redirected to it.
  if [ "$RUNC_MODE" = "cold" ]; then
    cleanup_cold
  fi
done
cleanup_cold

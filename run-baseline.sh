#!/usr/bin/env bash
set -euo pipefail

NAMESPACE="${1:-default}"
RUNS="${2:-100}"
OUT_LOG="${3:-k3s_direct_timings.jsonl}"

SPIN_IMAGE="ttl.sh/hello-spin:24h"
SPIN_PORT="80"

# Match these to your native Rust container image and port
RUNC_IMAGE="rust-native:latest"
RUNC_PORT="3000"

measure_pod() {
  local runtime="$1"
  local pod_name="direct-${runtime}-$(date +%s%N)"
  local start_ns pod_ip_ns ready_ns pod_ip ts http_status
  local pod_ip_ms runtime_init_ms total_ms target_port

  kubectl delete pods -n "$NAMESPACE" -l benchmark=direct --ignore-not-found --wait=true >/dev/null

  start_ns=$(date +%s%N)

  if [ "$runtime" = "spin" ]; then
    kubectl apply -n "$NAMESPACE" -f - >/dev/null <<EOF
apiVersion: v1
kind: Pod
metadata:
  name: ${pod_name}
  labels:
    benchmark: direct
    runtime: spin
spec:
  runtimeClassName: spin
  restartPolicy: Never
  containers:
    - name: app
      image: ${SPIN_IMAGE}
      imagePullPolicy: IfNotPresent
      command: ["/"]
      env:
        - name: SPIN_HTTP_LISTEN_ADDR
          value: "0.0.0.0:${SPIN_PORT}"
EOF
    target_port="$SPIN_PORT"
  else
    kubectl apply -n "$NAMESPACE" -f - >/dev/null <<EOF
apiVersion: v1
kind: Pod
metadata:
  name: ${pod_name}
  labels:
    benchmark: direct
    runtime: runc
spec:
  restartPolicy: Never
  containers:
    - name: app
      image: ${RUNC_IMAGE}
      imagePullPolicy: IfNotPresent
EOF
    target_port="$RUNC_PORT"
  fi

  # 1. Wait for Pod scheduling + CNI IP assignment
  pod_ip=""
  while [ -z "$pod_ip" ]; do
    pod_ip=$(kubectl get pod "$pod_name" -n "$NAMESPACE" -o jsonpath='{.status.podIP}' 2>/dev/null || true)
    [ -z "$pod_ip" ] && sleep 0.005
  done
  pod_ip_ns=$(date +%s%N)

  # 2. Poll until HTTP /hello succeeds and capture the HTTP status code
  http_status="000"
  while true; do
    http_status=$(curl -s -o /dev/null -w "%{http_code}" --max-time 0.5 "http://${pod_ip}:${target_port}/hello" 2>/dev/null || echo "000")
    if [ "$http_status" = "200" ]; then
      break
    fi
    sleep 0.005
  done
  ready_ns=$(date +%s%N)

  pod_ip_ms=$(awk "BEGIN { printf \"%.3f\", ($pod_ip_ns - $start_ns) / 1000000 }")
  runtime_init_ms=$(awk "BEGIN { printf \"%.3f\", ($ready_ns - $pod_ip_ns) / 1000000 }")
  total_ms=$(awk "BEGIN { printf \"%.3f\", ($ready_ns - $start_ns) / 1000000 }")
  ts=$(date -u +"%Y-%m-%dT%H:%M:%S.%9NZ")

  # Emit exact SmartBroker-compatible JSONL + breakdown fields
  printf '{"timestamp":"%s","method":"GET","path":"/hello","bytes_in":0,"runtime":"%s","start_mode":"cold","pod_name":"%s","status":%s,"pod_ip_ms":%s,"runtime_init_ms":%s,"duration_ms":%s}\n' \
    "$ts" "$runtime" "$pod_name" "$http_status" "$pod_ip_ms" "$runtime_init_ms" "$total_ms" | tee -a "$OUT_LOG"

  kubectl delete pod "$pod_name" -n "$NAMESPACE" --wait=true >/dev/null
}

for i in $(seq 1 "$RUNS"); do
  measure_pod "spin"
  measure_pod "runc"
done
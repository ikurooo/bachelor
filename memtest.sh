#!/usr/bin/env bash
set -euo pipefail

kubectl delete pod -l app=benchmark-app --grace-period=0 --force --ignore-not-found

NODE=$(kubectl get nodes -o jsonpath='{.items[0].metadata.name}')

RUNC_IMG=docker.io/library/rust-native:jwt
SPIN_IMG=ttl.sh/hello-spin-jwt:24h

ps -eo pid,rss,args | grep -E 'containerd-shim|pause|/bin/server' | grep -v grep || true

measure() {
  sleep 60
  avail=$(awk '/MemAvailable/{print $2}' /proc/meminfo)
  pss=$(for p in $(pgrep -f 'containerd-shim|/pause|/bin/server' || true); do
    sudo awk '/^Pss:/{print $2}' "/proc/$p/smaps_rollup" 2>/dev/null || true
  done | awk '{s+=$1} END{print s+0}')
  echo "$1 avail_kb=$avail pss_kb=$pss" | tee -a mem.txt
}

mkpods() {
  local mode="$1" count="$2" img="${3:-$SPIN_IMG}"
  for i in $(seq 1 "$count"); do
    if [ "$mode" = "runc" ]; then
      extra="  containers: [{name: app, image: $RUNC_IMG, imagePullPolicy: IfNotPresent}]"
    else
      extra="  runtimeClassName: spin
  containers: [{name: app, image: $img, imagePullPolicy: IfNotPresent, command: [\"/\"],
               env: [{name: SPIN_HTTP_LISTEN_ADDR, value: \"0.0.0.0:80\"}]}]"
    fi
    kubectl apply -f - <<EOF
apiVersion: v1
kind: Pod
metadata: {name: mem-${mode}-${i}, labels: {role: mem-test}}
spec:
  nodeName: $NODE
$extra
EOF
  done
  kubectl wait --for=condition=Ready pod -l role=mem-test --timeout=180s
}

touchpods() {
  local port="$1"
  for ip in $(kubectl get pod -l role=mem-test -o jsonpath='{.items[*].status.podIP}'); do
    curl -s -o /dev/null "http://${ip}:${port}/" || true
  done
}

cleanup() {
  kubectl delete pod -l role=mem-test --grace-period=0 --force --ignore-not-found
  kubectl wait --for=delete pod -l role=mem-test --timeout=180s || true
}

measure "baseline"
for N in 1 2 5 10 20; do
  mkpods runc "$N"; touchpods 3000; measure "runc-pods N=$N"; cleanup
  mkpods spin "$N"; touchpods 80;   measure "spin-pods N=$N"; cleanup
  measure "baseline"
done

mkspin() {
  local count="$1"
  mkdir -p mem
  rm -f mem/*
  {
    echo 'spin_manifest_version = 2'
    echo '[application]'
    echo 'name = "mem"'
    for i in $(seq 1 "$count"); do
      cp rwasm/target/wasm32-wasip2/release/rwasm.wasm "mem/f${i}.wasm"
      printf '\x00\x05\x04f%03d' "$i" >> "mem/f${i}.wasm" # unique custom section, so copies are not deduplicated
      printf '[[trigger.http]]\nroute = "/f%d/..."\ncomponent = "f%d"\n[component.f%d]\nsource = "mem/f%d.wasm"\n' "$i" "$i" "$i" "$i"
    done
  } > spin-mem.toml
  spin registry push -f spin-mem.toml "ttl.sh/spin-mem-${count}:24h"
}

for N in 1 2 5 10 20; do
  mkspin "$N"
  sudo k3s ctr images pull "ttl.sh/spin-mem-${N}:24h"
  sudo k3s ctr images pull "ttl.sh/spin-mem-${N}:24h"
  mkpods spin 1 "ttl.sh/spin-mem-${N}:24h"
  IP=$(kubectl get pod mem-spin-1 -o jsonpath='{.status.podIP}')
  for i in $(seq 1 "$N"); do
    curl -s -o /dev/null "http://${IP}/f${i}/" || true
  done
  measure "spin-host N=$N"
  cleanup
done

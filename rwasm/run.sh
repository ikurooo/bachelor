START_NS=$(date +%s%N)
../spin up --listen 127.0.0.1:3000 --quiet &
SPIN_PID=$!
trap "kill $SPIN_PID 2>/dev/null || true" EXIT

until curl -sf http://127.0.0.1:3000/hello >/dev/null; do :; done
END_NS=$(date +%s%N)

awk "BEGIN { printf \"spin_cli_cold_start_ms=%.3f\n\", ($END_NS - $START_NS) / 1000000 }"
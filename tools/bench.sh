#!/bin/bash
set -euo pipefail

COUNT="${COUNT:-5}"
BENCHTIME="${BENCHTIME:-1s}"
CPU="${CPU:-1,4}"
BENCH_REGEX="${BENCH_REGEX:-Benchmark}"
OUTPUT="${OUTPUT:-}"

cmd=(
    go test
    -run '^$'
    -bench "$BENCH_REGEX"
    -benchmem
    -count "$COUNT"
    -benchtime "$BENCHTIME"
    -cpu "$CPU"
)

if [[ -n "$OUTPUT" ]]; then
    mkdir -p "$(dirname "$OUTPUT")"
    "${cmd[@]}" | tee "$OUTPUT"
else
    "${cmd[@]}"
fi

# Performance Testing

This repository now includes a small synthetic benchmark suite intended to provide a stable baseline for later optimization work.

## Scope

The benchmark cases are microbenchmarks. They do not replace live OneDrive tests, but they do give repeatable numbers for core hot paths:

- config load and validation
- metadata parse and serialization
- cache set/get behavior
- directory-cache mutation
- rename-path metadata hydration
- dirty local metadata reads

Current benchmark coverage lives in:

- [perf_bench_test.go](../perf_bench_test.go)
- [graph_test.go](../graph_test.go)

## Run the full suite

```bash
tools/bench.sh
```

Default behavior:

- `COUNT=5`
- `BENCHTIME=1s`
- `CPU=1,4`
- `BENCH_REGEX=Benchmark`

## Common variants

Run only rename and dirty-local metadata benchmarks:

```bash
BENCH_REGEX='Benchmark(RenameMetadataHydration|DirtyLocalMetadataRead)' tools/bench.sh
```

Write results to a file for later comparison:

```bash
OUTPUT=./benchmarks/latest.txt tools/bench.sh
```

Run a faster single-pass check:

```bash
COUNT=1 BENCHTIME=200ms CPU=1 tools/bench.sh
```

## How to use this for optimization work

When changing cache, Graph, config, or metadata logic:

1. run `go test ./...`
2. run the full benchmark suite or a focused regex
3. save the output
4. compare `ns/op`, `B/op`, and `allocs/op`

For correctness-sensitive cache changes, also run:

```bash
go test -run 'TestCacheRenameCleanEntryHydratesOnlyOnce|TestDirtyIncompleteEntryRefetchesEveryTime|TestDirtyLocalMetadataSkipsGraphFetch' -v
```

## Important limitation

These benchmarks intentionally avoid the real network and FUSE kernel path so results stay stable between runs. They are best used to compare code changes inside the same environment, not to estimate end-user wall-clock latency on OneDrive.

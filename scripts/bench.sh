#!/usr/bin/env bash
set -euo pipefail
export CGO_ENABLED=0
go test -mod=readonly -tags 'sqlite_omit_load_extension fts5' ./internal/store \
    -run '^$' -bench '^(BenchmarkInsertLogs|BenchmarkInsertOTLPLogs|BenchmarkReleaseSearch|BenchmarkReleaseRecorder)$' \
    -benchmem -benchtime=1s -count=3 -timeout=5m
go test -mod=readonly -tags 'sqlite_omit_load_extension fts5' ./internal/hub -run '^TestHighVolumeFanout500$' -count=1 -v

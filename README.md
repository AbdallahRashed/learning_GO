# Learning Go for systems programming

Five systems-programming projects, each built in small commits, for a C++ developer who has
also learned Rust ([learning_rust](https://github.com/AbdallahRashed/learning_rust)).
Every project folder has one `README.md` that explains the whole project:
the architecture, each step, the Go concepts, the design decisions, and a
**C++ vs Rust vs Go** comparison.

| # | Project | Area | Main Go concepts |
|---|---------|------|------------------|
| 0 | (this setup) | tooling | modules, `go` command, gofmt, vet, staticcheck, race detector |
| 1 | [`01-dupfind`](01-dupfind) | concurrency | `io/fs`, errors as values, goroutines, channels, pipelines, worker pools, `context` |
| 2 | [`02-tcpproxy`](02-tcpproxy) | networking | `net`, goroutine per connection over epoll, half-close, `splice` zero-copy, health checks, graceful drain, `net/http` admin API |
| 3 | [`03-memlab`](03-memlab) | memory management | layout, escape analysis, allocation tests, slices, GC tuning (`GOGC`/`GOMEMLIMIT`), `sync.Pool`, weak pointers, arenas, `mmap` + `unsafe` |
| 4 | [`04-supervisor`](04-supervisor) | processes and the OS | `os/exec`, pipes, wait statuses, signals, process groups, `Pdeathsig`, Linux namespaces (a mini container), PID 1 duties |
| 5 | [`05-kvstore`](05-kvstore) | storage | the same database as learning_rust's `kvs`, in Go: binary format, crash recovery, native fuzzing, `RWMutex`, compaction, `net/http` API, no `spawn_blocking` needed |

**Start with [LEARNING_PLAN.md](LEARNING_PLAN.md)**: the order to study
the steps in, what to read alongside each project, what to rebuild from
memory, and self-check questions. Then read
[docs/GO_VS_CPP_VS_RUST.md](docs/GO_VS_CPP_VS_RUST.md), the language-level
comparison that every project builds on.

## Quick start

```sh
go version          # any Go ≥ 1.21 works: go.mod asks for 1.27.5 and Go downloads it
make                # gofmt check + go vet + staticcheck + tests under -race
go test ./...       # just the tests
```

`staticcheck` (Go's equivalent of clippy) is installed with
`go install honnef.co/go/tools/cmd/staticcheck@latest`.

## Repository layout

```
LEARNING_PLAN.md       how to follow the material, week by week
go.mod                 one module for the whole repo
Makefile               check / test / race / bench / cover
01-dupfind/            project 1: concurrent duplicate-file finder
02-tcpproxy/           project 2: TCP load balancer
03-memlab/             project 3: memory-management experiments
04-supervisor/         project 4: process supervisor and mini container
05-kvstore/            project 5: log-structured key-value store (same format as the Rust kvs)
docs/                  cross-project docs
```

## Following the commits

```sh
git log --oneline --reverse          # every commit is one step: "Project N, step x: ..."
git show <sha> --stat                # what the step touched
git show <sha>                       # the full diff: read it next to the project's README
```

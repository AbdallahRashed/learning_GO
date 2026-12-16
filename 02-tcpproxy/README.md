# Project 2: `tcpproxy`, a layer-4 load balancer

A TCP proxy relays bytes between clients and backend servers without
looking at them. It's what HAProxy (TCP mode), Envoy, AWS NLB or a
Kubernetes Service do. Small enough to write in a few hundred lines, but
it exercises everything about network programming: sockets, half-close,
zero-copy, timeouts, health checks, graceful shutdown.

```sh
go run ./02-tcpproxy/cmd/tcpproxy -listen 127.0.0.1:8080 \
    -backend 127.0.0.1:9001 -backend 127.0.0.1:9002 -balance leastconn \
    -max-conns 10000 -drain 10s -admin 127.0.0.1:9090
curl -s 127.0.0.1:9090/metrics
go tool pprof http://127.0.0.1:9090/debug/pprof/profile?seconds=10    # live CPU profile
```

```text
time=... level=INFO msg=proxying listen=127.0.0.1:8555 backend=127.0.0.1:9555
time=... level=INFO msg="connection closed" client=127.0.0.1:39914 backend=127.0.0.1:9555 up=77 down=4086 duration=1ms
```

| Step | Commit | What it adds |
|------|--------|--------------|
| 2a | single backend | `net.Listener`/`net.Conn`, goroutine per connection, `io.Copy` + `splice(2)`, half-close, `context.AfterFunc`, `log/slog` |
| 2b | load balancing | interfaces as strategies, atomics, `noCopy`/vet, passive + active health checks, panic mode, `testing/synctest` |
| 2c | production concerns | graceful drain (`context.WithoutCancel`), semaphore channels, deadlines, wrapper costs, `net/http` + `pprof` admin API |

## Architecture

```text
                         tcpproxy.Serve(ctx, ln)
 client ──► Accept ──► go handle(conn)
                          │ connect(): candidates = healthy backends not tried yet
                          │            (all of them if none is healthy: panic mode)
                          │            b := Balancer.Pick(candidates)    RoundRobin | LeastConn
                          │            dial b ── fails ──► mark b down, try the next
                          ▼
                       relay(client, backend)   2 × io.Copy (splice) + half-close
                       b.active ±1, b.total +1  (atomics, read by LeastConn)

 HealthCheck.Run(ctx, backends): one goroutine per backend
   every Interval: probe (TCP connect) ──► Fall failures in a row: down
                                       └─► Rise successes in a row: up

 ctx cancelled ──► listener closed: new clients refused
               └─► drain: wait for connections ─ DrainTimeout ─► forceClose() (connCtx) closes the rest
 MaxConns: a slot from `slots chan struct{}` before each Accept (backpressure into the listen backlog)
 IdleTimeout > 0: relay wraps both conns in idleConn (deadlines, shared last-activity) ─ no splice

 AdminHandler (net/http ServeMux): GET /metrics (JSON Stats) · GET /debug/pprof/* (live profiling)
```

---

## Step 2a: a single-backend proxy

### Blocking code, non-blocking runtime

```go
for {
    client, err := ln.Accept()       // blocks this goroutine, not a thread
    ...
    conns.Go(func() { p.handle(ctx, client) })
}
```

This is the "thread per connection" style from C++ textbooks, except each
connection costs a **goroutine** (a few KB), not an OS thread (8 MB of
stack reserve, a kernel task). Underneath, Go's runtime puts every socket
in **non-blocking mode** and registers it with **epoll**. When a goroutine
reads a socket with no data, the runtime parks the goroutine and runs
another one on the same thread; epoll wakes it when data arrives.

So you get the **code** of thread-per-connection with the **scalability**
of an event loop. 10,000 connections means 30,000 goroutines (one setup +
two copiers each), which is fine.

| | C++ | Rust | Go |
|---|---|---|---|
| Thread-per-connection | simple, doesn't scale past a few thousand | same (`std::net`, see learning_rust step 4a) | **goroutine** per connection, scales to 100k+ |
| Event loop | epoll/io_uring by hand, or Asio callbacks/coroutines | tokio: `async fn` + `.await` (step 4b) | the runtime's netpoller, invisible |
| Function colouring | coroutines are viral | `async` is viral; blocking in async stalls the runtime (kvs 8d) | **none**: every function may block |

### Relaying, half-close, and why both directions run at once

```go
wg.Go(func() { aToB = copyAndCloseWrite(b, a) })
wg.Go(func() { bToA = copyAndCloseWrite(a, b) })
wg.Wait()
```

The two directions **must** run concurrently. A sequential
"copy all a→b, then all b→a" deadlocks as soon as the backend's reply
fills the socket buffers (a few MB on loopback) before the request is fully
sent. `TestRelaysBothDirections` sends 8 MiB through an echo server to
prove there's no such deadlock.

When one direction reaches EOF (the peer called `shutdown(SHUT_WR)`, or
`CloseWrite` in Go), the proxy **half-closes** the other socket instead of
closing it. TCP is two independent byte streams, and closing one must not
cut off the other:

```text
client: write(request); shutdown(WR) ──► proxy sees EOF ──► backend.CloseWrite() (FIN)
backend: read until EOF; write(response); close ──► proxy copies response ──► client
```

**Experiments**, against `TestHalfCloseIsForwarded` (a backend that
answers only after EOF, like `wc` or an HTTP/1.0 upload):

| Change | Result |
|--------|--------|
| Don't forward the half-close at all | `i/o timeout (did the backend ever see EOF?)` after 10 s: the backend waits forever |
| `Close()` instead of `CloseWrite()` | `reply ""`: the response is thrown away |
| `CloseWrite()` (the code) | `received 12345 bytes` |

`CloseWrite` isn't on the `net.Conn` interface, so the code asks for it
with an inline interface and a type assertion:
`dst.(interface{ CloseWrite() error })`. `*net.TCPConn` and
`*net.UnixConn` have it; a TLS connection doesn't. This is the
"optional interface" pattern from project 1, used deliberately.

### Zero-copy: `io.Copy` becomes `splice(2)`

`io.Copy(dst, src)` checks whether `dst` implements `io.ReaderFrom`.
`*net.TCPConn` does, and on Linux its `ReadFrom` uses **`splice(2)`**
through a pipe: the bytes go from one socket buffer to the other **inside
the kernel**, never copied into the process.

**Experiment:** hide both optional interfaces with
`io.Copy(struct{ io.Writer }{dst}, struct{ io.Reader }{src})`, which
forces the generic userspace loop (read into a 32 KiB buffer, write it
out):

| `BenchmarkRelay` (64 MiB per connection, loopback) | Throughput | Syscalls (`strace -f -c`, 5 iterations) |
|---|---|---|
| `io.Copy(dst, src)` → `splice` | **4.0 GB/s** | 1,100 `splice` + 552 `write` |
| Wrapped: userspace copy | 2.5 GB/s | ~10,400 more `read`/`write` |

(Most of the ~41,000 `read`s in both runs are the benchmark's sink backend,
not the proxy.) Zero-copy here is **one line of ordinary code**. In C++
you'd write the `splice` + pipe dance yourself. In Rust, `std::io::copy`
specialises to `copy_file_range`/`splice`/`sendfile` for files and pipes,
and tokio has `splice` only through extra crates. The cost in Go is that
every wrapper around a `net.Conn` (for metrics, timeouts, TLS) silently
loses it. Step 2c measures that trade-off again.

### Cancelling blocking I/O: close the socket

Go has no way to interrupt a goroutine blocked in `Read`. The idiom is to
**close the file descriptor** from another goroutine, which makes the
blocked call return an error. `context.AfterFunc(ctx, f)` (Go 1.21) runs
`f` in a new goroutine when `ctx` is done:

```go
stop := context.AfterFunc(ctx, func() { client.Close(); backend.Close() })
defer stop()   // the connection ended first: unregister, don't close twice
```

The same trick unblocks `Accept` (`ln.Close()`). Alternatives:
`conn.SetDeadline(time.Now())` makes blocked calls fail with a timeout
error without closing, which is useful when you want to keep the socket.

### Testing networks for real, on loopback

- `net.Listen("tcp", "127.0.0.1:0")`: port 0 means "any free port", so
  tests run in parallel and never collide. Same as the Rust kvs e2e tests.
- Every test connection gets `SetDeadline(now + 10s)`, so a bug fails the
  test with `i/o timeout` instead of hanging CI. That's how the half-close
  experiment produced a readable error.
- Helpers take `testing.TB`, the interface shared by `*testing.T` and
  `*testing.B`, so the benchmark reuses `startBackend`/`startProxy`.
- **A bug in the test, found while writing it:** `stop()` was called
  explicitly *and* from `t.Cleanup`. The second call waited for a second
  result from `Serve` that never came, so the test hung 5 s and failed.
  `sync.OnceFunc` (Go 1.21) made it idempotent.

### Other Go concepts here

- **`log/slog`** (Go 1.21): structured logging. `logger.With("client",
  addr)` returns a child logger that adds the field to every message.
  Tests use `slog.New(slog.DiscardHandler)` (Go 1.24).
- **`cmp.Or(a, b)`** returns the first non-zero argument: the idiom for
  defaults (`cmp.Or(p.DialTimeout, 5*time.Second)`).
- **`net.Dialer.DialContext`**: the dial is cancelled with the context, and
  bounded by `Timeout`.
- **Accept back-off**: on a temporary error (`EMFILE`, out of file
  descriptors) Serve sleeps 5 ms, doubling up to 1 s, like `net/http`.
  Retrying immediately would spin at 100% CPU, because the error repeats
  until some connection closes.

### Exercises

1. Add `-proxy-protocol`: send a [PROXY protocol v1](https://www.haproxy.org/download/2.8/doc/proxy-protocol.txt)
   header (`PROXY TCP4 <client ip> <proxy ip> <client port> <proxy port>\r\n`)
   to the backend first, so it learns the real client address. Does it
   break `splice`?
2. Count bytes per direction **without** losing `splice`. (Hint: `io.Copy`
   returns the count; you only need a total at the end.)
3. Run `strace -f -e trace=splice,pipe2 bin/tcpproxy ...` and find the
   pipe Go creates for `splice`. Is it reused between connections?

---

## Step 2b: several backends, balancing, health checks

### Interfaces as strategies

```go
type Balancer interface {
    Pick(candidates []*Backend) *Backend
}
```

`RoundRobin` and `LeastConn` are two implementations. They are the
Strategy pattern without any ceremony: no base class, no registration. A
user of the package can write a third (consistent hashing on the client
IP) and pass it in, and it satisfies the interface without importing
anything new.

Go style: **interfaces are small, and defined by the consumer.** `Proxy`
needs exactly one method, so the interface has exactly one method. The
standard library is full of these (`io.Reader`, `io.Writer`,
`fmt.Stringer`, `sort.Interface`). C++ leans towards big abstract base
classes; Rust traits are in between.

| | C++ | Rust | Go |
|---|---|---|---|
| Strategy | abstract base class + `std::unique_ptr<Base>`, or a template parameter | `Box<dyn Balancer>` or a generic `B: Balancer` | an interface value: `Balancer` (a pair of type pointer + data pointer) |
| Who declares "implements" | the class (`: public Base`) | the impl (`impl Balancer for RoundRobin`) | **nobody**: having the method is enough |
| Zero-size strategy | empty class (EBO tricks) | unit struct `struct LeastConn;` | `struct{}` (`LeastConn{}`), no allocation |

### Shared statistics: atomics, and why a `Backend` can't be copied

`Backend.active` is incremented and decremented by every connection
goroutine and read by `LeastConn` from all of them, so it's an
`atomic.Int64`. The first time I wrote `func snapshot(b *Backend) Backend
{ return *b }`, `go vet` refused:

```text
return copies lock value: tcpproxy.Backend contains sync/atomic.Bool contains sync/atomic.noCopy
```

Atomic types (and `sync.Mutex`, `sync.WaitGroup`, `sync.Once`) contain a
zero-size `noCopy` marker that vet's *copylocks* check looks for. Copying
one would give two independent counters, a silent bug. In Rust, `AtomicI64`
isn't `Clone`, so that copy doesn't compile at all. In C++, `std::atomic`'s
copy constructor is deleted. In Go, it's a vet warning, which `make`
treats as an error.

### Health checks: passive, active, and "panic mode"

**Passive:** when a dial fails, `connect` marks the backend down
(`CompareAndSwap(true, false)`, so only one goroutine logs it) and tries
the next. Real traffic is the probe. A client only fails if **every**
backend refuses.

**Active:** `HealthCheck.Run` starts one goroutine per backend, each with
a `time.Ticker`. HAProxy-style hysteresis: `Fall` (3) failures in a row
take a backend down, `Rise` (2) successes bring it back. One lost probe
doesn't flap a backend in and out of rotation.

**Panic mode:** if **no** backend is healthy, `connect` tries all of them
anyway, and a successful dial marks that backend healthy again. Health
data can be stale (the proxy started before the backends, or no health
checker is running at all), and refusing every client is the worst
possible outcome. Envoy calls this the *panic threshold*.
`TestPanicModeRecoversStaleHealth` checks it.

Live demo: two `python3 -m http.server` backends, one killed and then
restarted, with `-health-interval 200ms`:

```text
200 200 200 200              ← both backends up
200 200 200 200              ← 9562 killed: still all 200 (passive check + retry)
level=WARN msg="backend down" backend=127.0.0.1:9562 err="dial tcp 127.0.0.1:9562: connect: connection refused"
level=INFO msg="backend up" backend=127.0.0.1:9562        ← restarted: 2 good probes later
```

### Testing time without waiting: `testing/synctest`

The health checker runs on a ticker. A real-time test of "3 failures at
1 s intervals, then 2 successes" takes 6 seconds and is flaky on a loaded
CI machine. `testing/synctest` (Go 1.25) runs the test in a **bubble**
with a **fake clock**:

```go
synctest.Test(t, func(t *testing.T) {
    go hc.Run(ctx, []*Backend{b})
    time.Sleep(time.Second) // returns instantly: virtual time jumps 1 s
    synctest.Wait()         // until every goroutine in the bubble is blocked
    if !b.Healthy() { ... }
})
```

- Time inside the bubble only moves when **every** goroutine in it is
  blocked, and then it jumps straight to the next timer. Sleeps, tickers,
  `time.After` and `context.WithTimeout` all use the fake clock.
- `synctest.Wait()` returns once all other goroutines are blocked: "the
  checker has finished handling that tick".
- Result: `TestHealthCheckRiseAndFall` checks 6 seconds of behaviour in
  **0.00 s**, deterministically, and asserts that exactly 6 virtual
  seconds passed.
- It only works for code whose blocking is visible to the runtime
  (channels, timers, mutexes). Real network I/O isn't, which is why the
  probe is injected as a function field (`Probe`) and faked.

In C++ and Rust you'd inject a clock interface everywhere (tokio has
`time::pause()` for its own timers, the closest equivalent). In Go the
standard `time` package itself becomes fake, without changing the code
under test.

### Other Go concepts here

- **`flag.Func`**: a flag that may be repeated (`-backend a -backend b`).
- **`sync.Once`** sets the default `Balancer` once, even if `Serve` runs
  on several listeners at the same time. Writing `p.Balancer` from two
  goroutines would be a data race.
- **Reservoir sampling** in `LeastConn`: picks uniformly among tied
  backends in one pass, using `math/rand/v2`, whose top-level functions
  are safe for concurrent use.
- **`if ups++; ups >= rise {`**: an `if` with an init statement; scoping
  short statements to the condition is common Go.

### Exercises (2b)

4. Add a `ConsistentHash` balancer keyed on the client IP (use
   `hash/maphash`). What happens to existing clients when a backend goes
   down?
5. Weighted round-robin: `-backend 10.0.0.1:80=3`. Look up "smooth
   weighted round-robin" (nginx's algorithm).
6. An HTTP health probe: `GET /healthz` must return 200. Test it with
   `httptest.NewServer` (real network: you can't use `synctest` here. Why?).

---

## Step 2c: graceful drain, limits, idle timeouts, admin API

### Graceful drain: two contexts

Deploying a new version means stopping the old one. Cutting every
connection at that moment breaks clients mid-request. A graceful
shutdown **stops accepting, lets open connections finish, and only then
closes what's left**:

```go
stop := context.AfterFunc(ctx, func() { ln.Close() })          // ctx: "stop accepting"
connCtx, forceClose := context.WithCancel(context.WithoutCancel(ctx)) // connCtx: "kill connections"
...
conns.Go(func() { p.handle(connCtx, client) })
...
func (p *Proxy) drain(conns *sync.WaitGroup, forceClose context.CancelFunc) {
    select {
    case <-done:              // every connection finished on its own
    case <-timer.C:           // DrainTimeout
        forceClose()          // closes the stragglers' sockets
        <-done
    }
}
```

The key is that connections must **not** use `ctx`. Cancelling it must
stop the listener only. `context.WithoutCancel(ctx)` (Go 1.21) keeps the
parent's values but drops its cancellation, and `WithCancel` on top of it
gives an independent kill switch. Live demo (`-drain 3s`, a client that
sends its request 1.5 s after connecting):

```text
level=INFO msg=draining connections=1 timeout=3s
new client during drain: 000 (000 = refused)
HTTP/1.0 200 OK                         ← the slow client still got its answer
level=INFO msg="shut down"
```

`net/http` has the same thing built in (`http.Server.Shutdown(ctx)`),
which the admin server uses. The CLI also calls `stop()` from
`NotifyContext` as soon as the first signal arrives, so **a second
Ctrl-C kills the process immediately**, the convention for servers.

### `MaxConns`: a channel as a semaphore

```go
slots := make(chan struct{}, p.MaxConns)
slots <- struct{}{}   // acquire (blocks when full)
<-slots               // release
```

A buffered channel of empty structs is Go's counting semaphore (`struct{}`
is zero bytes). The slot is taken **before** `Accept`, so at the limit the
proxy simply stops accepting. New clients' handshakes still complete in
the kernel, and they wait in the **listen backlog** until a slot frees.
`TestMaxConnsAppliesBackpressure` shows exactly that: the third client
connects and sends a byte, gets nothing for 200 ms, and is served as soon
as the first client leaves. (The alternative, accept-then-close, gives
faster failure but no queueing. Which is better depends on the clients.)

A detail that matters: when unlimited, `slots` is **`nil`**, and the code
checks `slots != nil` before using it. A send on a nil channel blocks
forever, which is occasionally useful in a `select` (it disables a case)
and fatal everywhere else.

### Idle timeouts, and what a wrapper costs

`SetReadDeadline(t)` makes a blocked `Read` fail with
`os.ErrDeadlineExceeded` at time `t`. `idleConn` re-arms it before each
read and write. On a timeout it gives up only if the **other direction** has
been quiet too (a shared `atomic.Int64` with the last activity time). A
client downloading a big file sends nothing for minutes, and that's not
idle. `TestIdleTimeout` checks both cases.

But `idleConn` isn't a `*net.TCPConn`, so `io.Copy` can't `splice`:

| `BenchmarkRelay` (64 MiB, loopback) | Throughput |
|---|---|
| no idle timeout (`splice`) | **4.0 GB/s** |
| `-idle-timeout 30s` (userspace copy + deadlines) | 2.45 GB/s (−40%) |

Almost all of the loss is the userspace copy (2a measured 2.5 GB/s for
it); re-arming deadlines is cheap. That's why `IdleTimeout` defaults to
off. Exercise 7 gets both features.

**Bug caught by the tests:** the first `idleConn` broke half-close.
`TestHalfCloseWithIdleTimeout` failed with `reply ""`. Embedding the
`net.Conn` *interface* promotes only its methods, `CloseWrite` isn't one,
so `copyAndCloseWrite`'s type assertion failed and it fell back to
`Close()`. It's the same trap as project 1's `countingFile`, and the fix
is the same: forward the optional method by hand. The general lesson:
**every wrapper type in Go must decide which optional interfaces to
re-expose** (`CloseWrite`, `ReadFrom`, `WriteTo`, `http.Flusher`,
`http.Hijacker`...). Embedding the concrete `*net.TCPConn` instead would
promote *all* of them, including `ReadFrom`, which would then bypass the
wrapper's `Write` deadline. Neither choice is automatically right.

### The admin API: `net/http` and `pprof`

```go
mux := http.NewServeMux()
mux.HandleFunc("GET /metrics", ...)              // Go 1.22 patterns: method + path
mux.HandleFunc("GET /debug/pprof/", pprof.Index)
```

- **Method patterns** (Go 1.22): `"GET /metrics"` also answers `POST` with
  `405 Method Not Allowed` automatically (tested).
- **`pprof` in production**: `go tool pprof
  http://host:9090/debug/pprof/profile?seconds=10` records a live CPU
  profile of the running proxy. `/debug/pprof/goroutine?debug=1` lists
  every goroutine with its stack; the test checks that the relay
  goroutines show up. Go ships this in the standard library; C++ and Rust
  services need perf, an agent, or a crate.
- **The side-effect import trap:** `import _ "net/http/pprof"` registers
  handlers on `http.DefaultServeMux` from an `init()` function, so any
  server using the default mux suddenly exposes profiling, possibly to
  the internet. The code uses its own mux and registers explicitly.
- **`httptest.NewRecorder()`** calls a handler without any server or
  socket: the fastest way to test HTTP code.
- `Stats()` reads each atomic separately, so the snapshot isn't
  consistent as a whole. For monitoring that's normal and fine; a
  consistent snapshot would need a lock on the hot path.

### Two test bugs, one lesson

Both projects so far hit the same mistake in **test helpers**: receiving a
single result twice.

- 2a: `stop()` waited on `done` from both the test and `t.Cleanup` (fixed
  with `sync.OnceFunc`).
- 2c: `serveCtx` sent Serve's error on a channel; the test received it,
  then the cleanup waited for a second value forever (`go test -timeout
  30s` dumped the goroutines: `serveCtx.func2 [chan receive]`). Fixed by
  **closing** a `done` channel: a send is received once, a close is seen
  by every receiver.

### C++ vs Rust vs Go

| | C++ | Rust (tokio) | Go |
|---|---|---|---|
| Graceful shutdown | flags + condition variables, by hand | `CancellationToken` + `TaskTracker` (learning_rust 4b) | two contexts + `WaitGroup`; `http.Server.Shutdown` built in |
| Semaphore | `std::counting_semaphore` (C++20) | `tokio::sync::Semaphore` | `make(chan struct{}, n)` |
| Socket timeouts | `setsockopt(SO_RCVTIMEO)` or the event loop's timers | `tokio::time::timeout(fut)` | `SetReadDeadline`: absolute time, wakes the blocked goroutine |
| Wrapping a socket | a decorator class; virtual calls | a wrapper type implementing `AsyncRead/AsyncWrite` | embed `net.Conn`; re-expose optional interfaces by hand |
| Live profiling | perf, eBPF, vendor agents | perf, `tokio-console` | `net/http/pprof`, in the standard library |

### Exercises (2c)

7. **Idle timeout without losing `splice`.** Copy in chunks with
   `io.CopyN(dst, src, 1<<20)`. `*net.TCPConn.ReadFrom` still splices from
   an `*io.LimitedReader`. Update the activity time between chunks. What
   goes wrong for a slow interactive session that sends 10 bytes per
   second, and how would you fix it?
8. Change `MaxConns` to accept-then-close (refuse over the limit). Write
   a test that tells the two behaviours apart.
9. Add `/metrics` in the Prometheus text format (`# TYPE tcpproxy_active
   gauge` ...) without any dependency.

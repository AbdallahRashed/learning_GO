# Project 2: `tcpproxy`, a layer-4 load balancer

A TCP proxy relays bytes between clients and backend servers without
looking at them. It's what HAProxy (TCP mode), Envoy, AWS NLB or a
Kubernetes Service do. Small enough to write in a few hundred lines, but
it exercises everything about network programming: sockets, half-close,
zero-copy, timeouts, health checks, graceful shutdown.

```sh
go run ./02-tcpproxy/cmd/tcpproxy -listen 127.0.0.1:8080 -backend 127.0.0.1:9000
```

```text
time=... level=INFO msg=proxying listen=127.0.0.1:8555 backend=127.0.0.1:9555
time=... level=INFO msg="connection closed" client=127.0.0.1:39914 backend=127.0.0.1:9555 up=77 down=4086 duration=1ms
```

| Step | Commit | What it adds |
|------|--------|--------------|
| 2a | single backend | `net.Listener`/`net.Conn`, goroutine per connection, `io.Copy` + `splice(2)`, half-close, `context.AfterFunc`, `log/slog` |

## Architecture

```text
               tcpproxy.Serve(ctx, ln)
 client ──► ln.Accept() ──► go handle(conn) ──► net.Dialer.DialContext(backend)
                                  │
                                  └─ relay(client, backend)
                                       ├─ go io.Copy(backend, client); backend.CloseWrite()
                                       └─ go io.Copy(client, backend); client.CloseWrite()

 ctx cancelled ──► context.AfterFunc: ln.Close()        → Accept returns, Serve stops accepting
               └─► context.AfterFunc: client/backend.Close() → blocked copies return
 Serve returns only after every connection goroutine has finished (WaitGroup)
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

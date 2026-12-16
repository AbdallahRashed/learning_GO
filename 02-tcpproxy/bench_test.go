package tcpproxy

import (
	"io"
	"net"
	"testing"
)

// Throughput through the proxy on loopback: client → proxy → backend,
// which discards everything and reports the count when the client is done.
//
//	go test -run '^$' -bench Relay ./02-tcpproxy
func BenchmarkRelay(b *testing.B) {
	sink := func(c net.Conn) {
		n, _ := io.Copy(io.Discard, c)
		var buf [8]byte
		for i := range buf {
			buf[i] = byte(n >> (8 * i))
		}
		c.Write(buf[:])
	}
	addr, _ := startProxy(b, &Proxy{Backends: []*Backend{NewBackend(startBackend(b, sink))}, Logger: quiet})

	const size = 64 << 20
	chunk := make([]byte, 1<<20)
	b.SetBytes(size)
	for b.Loop() {
		c, err := net.Dial("tcp", addr)
		if err != nil {
			b.Fatal(err)
		}
		for range size / len(chunk) {
			if _, err := c.Write(chunk); err != nil {
				b.Fatal(err)
			}
		}
		c.(*net.TCPConn).CloseWrite()
		if _, err := io.ReadAll(c); err != nil {
			b.Fatal(err)
		}
		c.Close()
	}
}

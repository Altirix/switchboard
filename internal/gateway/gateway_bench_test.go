package gateway

import (
	"context"
	"fmt"
	"net/http"
	"testing"
)

// benchCall is one tools/call of the echo tool of the test server.
const benchCall = `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"echo","arguments":{"x":1}}}`

// benchSend sends one call. It reports a bad reply with Errorf, as RunParallel calls it on other goroutines.
func benchSend(b *testing.B, e *env, sid string) {
	b.Helper()
	r, err := e.send(context.Background(), http.MethodPost, sid, benchCall)
	if err != nil || r.status != http.StatusOK || len(r.msgs) != 1 || r.msgs[0].Error != nil {
		b.Errorf("call = %d %s, %v", r.status, r.body, err)
	}
}

// BenchmarkToolCall sends tool calls one after the other through HTTP, the gateway and a server process.
func BenchmarkToolCall(b *testing.B) {
	e := newEnv(b, nil)
	sid := e.open()
	b.ReportAllocs()
	for b.Loop() {
		benchSend(b, e, sid)
	}
}

// BenchmarkToolCallParallel sends tool calls on one session from many clients at the same time.
func BenchmarkToolCallParallel(b *testing.B) {
	e := newEnv(b, nil)
	sid := e.open()
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			benchSend(b, e, sid)
		}
	})
}

// BenchmarkAdmit admits a session beside many live sessions. It does not start a process.
func BenchmarkAdmit(b *testing.B) {
	const live = 500
	e := newEnv(b, func(c *Config, _ *Options) { editKind(c, func(k *Kind) { k.MaxSessions = live + 1 }) })
	p := e.srv.project("p")
	for i := range live {
		id := fmt.Sprintf("L%04d", i)
		e.srv.sessions[id] = newSession(e.srv, p, id, "bench", "1", nil)
	}
	b.Cleanup(func() {
		for i := range live {
			e.srv.remove(fmt.Sprintf("L%04d", i))
		}
	})
	sess := newSession(e.srv, p, "new", "bench", "1", nil)
	b.ReportAllocs()
	for b.Loop() {
		if code, err := e.srv.admit(sess); code != 0 {
			b.Fatal(err)
		}
		e.srv.remove(sess.id)
	}
}

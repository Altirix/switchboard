package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Altirix/switchboard/internal/jsonrpc"
	"github.com/Altirix/switchboard/internal/testmcp"
)

// modeEnv is an env whose server runs in a mode of testmcp.
func modeEnv(t *testing.T, mode string, change func(k *Kind)) *env {
	t.Helper()
	return newEnv(t, func(c *Config, _ *Options) {
		editKind(c, func(k *Kind) {
			k.Server.Env[testmcp.EnvVar] = mode
			if change != nil {
				change(k)
			}
		})
	})
}

// code gives the error code of a reply, or 0 for a result.
func code(m jsonrpc.Message) int {
	if m.Error == nil {
		return 0
	}
	return m.Error.Code
}

func TestBatchOverTheLimitIsRefused(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	sid := e.open()
	batch := func(n int) string {
		parts := make([]string, n)
		for i := range parts {
			parts[i] = fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"ping"}`, i)
		}
		return "[" + strings.Join(parts, ",") + "]"
	}
	if r := e.do(http.MethodPost, sid, batch(maxBatch)); r.status != http.StatusOK || len(r.msgs) != maxBatch {
		t.Fatalf("batch at the limit: %d, %d replies", r.status, len(r.msgs))
	}
	r := e.do(http.MethodPost, sid, batch(maxBatch+1))
	if r.status != http.StatusBadRequest || len(r.msgs) != 1 || code(r.msgs[0]) != jsonrpc.CodeInvalidRequest {
		t.Fatalf("batch over the limit: %d %s", r.status, r.body)
	}
}

// A batch of small requests cannot make a reply of any size: once the replies pass maxReplyBytes, the rest fail.
func TestRepliesOfAPOSTAreBounded(t *testing.T) {
	t.Parallel()
	big := strings.Repeat("x", 3<<20)
	f := &fakeCap{tools: []Tool{{
		Definition: json.RawMessage(`{"name":"big","inputSchema":{"type":"object"}}`),
		Call:       func(context.Context, *Session, json.RawMessage) (string, error) { return big, nil },
	}}}
	e := capEnv(t, f)
	sid := e.open()
	// The session's handleAll, not a POST: the client's parse of the large reply is slow with the race detector.
	const n = 8 // Each call gives 3 MiB, so the sixth passes 16 MiB.
	msgs := make([]jsonrpc.Message, n)
	for i := range msgs {
		msgs[i] = jsonrpc.NewRequest(int64(i), "tools/call", json.RawMessage(`{"name":"big"}`))
	}
	replies := e.srv.session(sid).handleAll(context.Background(), msgs)
	if len(replies) != n {
		t.Fatalf("%d replies", len(replies))
	}
	for i, m := range replies {
		want := 0
		if i >= 6 {
			want = CodeReplyTooLarge
		}
		if code(m) != want || string(m.ID) != strconv.Itoa(i) {
			t.Errorf("reply %d: id %s, code %d, want %d", i, m.ID, code(m), want)
		}
	}
}

func TestCallParamsReadEachKeyOnce(t *testing.T) {
	t.Parallel()
	for params, want := range map[string]string{
		`{"name":"a","arguments":{"x":1},"_meta":{}}`: `a {"x":1}`,
		`{"\u006eame":"\u0061b"}`:                     `ab `,
		`{"n\u0061me":"a"}`:                           `a `,
		`{}`:                                          ` `,
		`{"a":1,"b":2,"c":3,"d":4,"e":5,"f":6,"g":7,"h":8,"i":9,"name":"many"}`: `many `,
	} {
		name, args, err := callParams(json.RawMessage(params))
		if err != nil || name+" "+string(args) != want {
			t.Errorf("%s = %q %s %v, want %q", params, name, args, err, want)
		}
	}
	for _, params := range []string{
		`[]`, `null`, `"x"`, ``, `{"name":1}`, `{"name":"a"`, `{"name":"a",}`,
		`{"name":"a","name":"b"}`,
		`{"name":"a","n\u0061me":"b"}`,
		`{"x":1,"x":2,"name":"a"}`,
		`{"a":1,"b":2,"c":3,"d":4,"e":5,"f":6,"g":7,"h":8,"i":9,"a":10}`,
		`{"a":1,"b":2,"c":3,"d":4,"e":5,"f":6,"g":7,"h":8,"i":9,"i":10}`,
		`{"name":"a","Name":"b"}`,
		`{"NAME":"a"}`,
		`{"name":"a","arguments":{},"Arguments":{}}`,
		`{"name":"a","argument\u017f":{}}`, // U+017F, the long s, folds to s.
	} {
		if _, _, err := callParams(json.RawMessage(params)); err == nil {
			t.Errorf("%s: no error", params)
		}
	}
}

// The CallCheckers and the server must read one name from a call. Params that could be read in two ways are refused
// before the checkers run.
func TestAmbiguousCallParamsAreRefused(t *testing.T) {
	t.Parallel()
	f := &fakeCap{}
	e := capEnv(t, f)
	sid := e.open()
	for _, params := range []string{
		`{"name":"echo","Name":"write","arguments":{}}`,
		`{"name":"write","name":"echo","arguments":{}}`,
		`{"name":"echo","arguments":{},"Arguments":{"path":"x"}}`,
	} {
		if m := e.call(sid, "tools/call", params); code(m) != jsonrpc.CodeInvalidParams {
			t.Errorf("%s = %+v", params, m)
		}
	}
	if got := f.seen(); len(got) != 1 || got[0] != "open " {
		t.Errorf("hooks = %v, want no check", got)
	}
	if got := text(t, e.call(sid, "tools/call", `{"name":"echo","arguments":{"a":1}}`)); got != `{"a":1}` {
		t.Errorf("echo = %q", got)
	}
}

// A server that stops reading its input cannot hold a call past callTimeout. The gateway kills it, and the session
// is broken.
func TestDeafServerIsKilled(t *testing.T) {
	t.Parallel()
	e := modeEnv(t, testmcp.ModeDeaf, func(k *Kind) { k.CallTimeout = Duration(200 * time.Millisecond) })
	sid := e.open()
	if m := e.tool(sid, "whoami"); code(m) != CodeCallTimeout {
		t.Fatalf("first call = %+v", m)
	}
	// The server reads no more. A large call fills its input, and the write must stop at callTimeout. When the
	// write stops part way, the gateway kills the server, and the next call finds it stopped. A slow machine may
	// reach callTimeout before the write starts: then nothing went out, and the server lives.
	big := strings.Repeat("b", 256<<10)
	for i := 0; ; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), wait)
		r := e.doCtx(ctx, http.MethodPost, sid, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"echo","arguments":{"a":"`+big+`"}}}`)
		cancel()
		if len(r.msgs) == 1 && code(r.msgs[0]) == CodeServerStopped && i > 0 {
			break
		}
		if len(r.msgs) != 1 || code(r.msgs[0]) != CodeCallTimeout || i == 20 {
			t.Fatalf("large call %d: %d %.200s", i, r.status, r.body)
		}
	}
	s := e.srv.session(sid)
	waitFor(t, "the broken state", func() bool { return s.State() == StateBroken })
	if m := e.tool(sid, "whoami"); code(m) != CodeServerStopped {
		t.Errorf("after the kill = %+v", m)
	}
}

// The end of a session stops a server that hangs in initialize, and the end path waits for it.
func TestEndStopsAServerThatHangsInInitialize(t *testing.T) {
	t.Parallel()
	e := modeEnv(t, testmcp.ModeHangInit, nil)
	sid := e.open()
	s := e.srv.session(sid)
	got := e.sendAsync(sid, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"whoami"}}`)
	waitFor(t, "the bind", func() bool { return locked(&s.mu, func() bool { return s.binding != nil }) })
	if r := e.do(http.MethodDelete, sid, ""); r.status != http.StatusNoContent {
		t.Fatalf("DELETE: %d", r.status)
	}
	if !s.bindLock.TryLock() {
		t.Fatal("the end path returned before the bind")
	}
	s.bindLock.Unlock()
	r := receive(t, got)
	if len(r.msgs) != 1 || code(r.msgs[0]) != CodeSessionEnding {
		t.Errorf("call = %d %s", r.status, r.body)
	}
	if s.State() != StateEnded || locked(&s.mu, func() bool { return s.proc != nil }) {
		t.Errorf("state %s, want ended without a process", s.State())
	}
}

func TestParkedIsFinal(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	sid := e.open()
	s := e.srv.session(sid)
	setState(s, StateParked) // TestStreamOfAnEndingSession checks the GET of a parked session.
	s.end("again")
	if s.State() != StateParked {
		t.Errorf("state = %s: the end path ran again", s.State())
	}
	setState(s, StateNew)
}

// Two calls with one id would share one entry for notifications/cancelled. The second is refused.
func TestDuplicateIDInFlightIsRefused(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	sid := e.open()
	e.tool(sid, "whoami")
	got := e.slowCall(t, sid)
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	r := e.doCtx(ctx, http.MethodPost, sid, `{"jsonrpc":"2.0","id":"slow-1","method":"tools/call","params":{"name":"echo"}}`)
	if len(r.msgs) != 1 || code(r.msgs[0]) != jsonrpc.CodeInvalidRequest || string(r.msgs[0].ID) != `"slow-1"` {
		t.Fatalf("second call: %d %s", r.status, r.body)
	}
	e.do(http.MethodPost, sid, `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":"slow-1"}}`)
	if r := receive(t, got); len(r.msgs) != 1 || !strings.Contains(r.msgs[0].Error.Message, "client cancelled") {
		t.Errorf("first call = %s", r.body)
	}
	if text(t, e.call(sid, "tools/call", `{"name":"echo","arguments":{}}`)) != `{}` {
		t.Error("the id is free again after the call")
	}
}

// A GET stream that the client does not read holds at most streamMaxBytes. Then the gateway closes it.
func TestStreamBufferIsBoundedInBytes(t *testing.T) {
	t.Parallel()
	log := &lockedLog{}
	e := newEnv(t, func(_ *Config, o *Options) { o.Log = slog.New(slog.NewTextHandler(log, nil)) })
	sid := e.open()
	s := e.srv.session(sid)
	ch := make(chan []byte, streamBuffer)
	s.mu.Lock()
	s.stream = ch
	s.mu.Unlock()
	note := jsonrpc.NewNotification("notifications/message", json.RawMessage(`"`+strings.Repeat("a", 1<<20)+`"`))
	for range 9 {
		s.fromChild(note)
	}
	// Check before reading the channel: a stream that stays open must fail the test, not hang it.
	if locked(&s.mu, func() bool { return s.stream != nil || s.streamBytes != 0 }) {
		t.Fatal("the stream is still open")
	}
	if n := len(ch); n != 7 {
		t.Errorf("%d messages waited, want 7 of 1 MiB", n)
	}
	if !strings.Contains(log.String(), "GET stream closed") {
		t.Errorf("log = %s", log.String())
	}
}

// The GET stream gives back the bytes of each message that it sends.
func TestStreamCountsBytesItSends(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	sid := e.open()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, _, lines := e.stream(ctx, sid)
	e.tool(sid, "notify")
	nextData(t, lines)
	s := e.srv.session(sid)
	if n := locked(&s.mu, func() int { return s.streamBytes }); n != 0 {
		t.Errorf("%d bytes wait after the stream sent them", n)
	}
}

// endingCap ends its session in Prepare, as if the end path ran while the server started.
type endingCap struct{}

func (endingCap) Name() string { return "workspace" }

func (endingCap) Prepare(_ context.Context, s *Session) error {
	setState(s, StateEnding)
	return nil
}

func TestBindStopsTheServerOfASessionThatEnded(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(c *Config, o *Options) {
		editKind(c, func(k *Kind) { k.Capabilities = []string{"workspace"}; k.Workspace = "scratch" })
		o.Capabilities = workspaceFactory(endingCap{}, nil)
	})
	sid := e.open()
	if m := e.tool(sid, "whoami"); code(m) != CodeSessionEnding {
		t.Errorf("call = %+v", m)
	}
	s := e.srv.session(sid)
	if locked(&s.mu, func() bool { return s.proc != nil || s.binding != nil }) {
		t.Error("the session holds a server")
	}
}

// A call whose context ended before it reached the server gets the cancel error, not a stopped server.
func TestCallCancelledBeforeTheWrite(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	sid := e.open()
	e.tool(sid, "whoami")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	replies := e.srv.session(sid).handleAll(ctx, []jsonrpc.Message{jsonrpc.NewRequest(1, "tools/call", json.RawMessage(`{"name":"echo"}`))})
	if len(replies) != 1 || code(replies[0]) != jsonrpc.CodeInternalError || !strings.Contains(replies[0].Error.Message, "cancelled") {
		t.Errorf("replies = %+v", replies)
	}
	if e.srv.session(sid).State() != StateBound {
		t.Error("the server must live: nothing went out")
	}
}

// A stream may hold exactly streamMaxBytes. The next byte closes it.
func TestStreamBufferHoldsExactlyTheLimit(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	s := e.srv.session(e.open())
	ch := make(chan []byte, streamBuffer)
	s.mu.Lock()
	s.stream = ch
	s.mu.Unlock()
	note := func(n int) jsonrpc.Message {
		return jsonrpc.NewNotification("x", json.RawMessage(`"`+strings.Repeat("a", n)+`"`))
	}
	empty, err := jsonrpc.Encode([]jsonrpc.Message{note(0)}, false)
	must(t, err)
	s.fromChild(note(streamMaxBytes - len(empty)))
	if locked(&s.mu, func() bool { return s.stream == nil || s.streamBytes != streamMaxBytes }) || len(ch) != 1 {
		t.Fatalf("a message of exactly %d bytes must wait", streamMaxBytes)
	}
	s.fromChild(note(0))
	if locked(&s.mu, func() bool { return s.stream != nil }) || len(ch) != 1 {
		t.Error("one more message must close the stream")
	}
}

func TestReplySize(t *testing.T) {
	t.Parallel()
	ok := jsonrpc.Message{ID: json.RawMessage(`"ab"`), Result: json.RawMessage(`{"x":1}`)}
	failed := jsonrpc.Message{ID: json.RawMessage(`7`), Error: &jsonrpc.Error{Message: "bad", Data: json.RawMessage(`[1,2]`)}}
	if got := replySize(ok); got != 4+7 {
		t.Errorf("size of a result = %d, want 11", got)
	}
	if got := replySize(failed); got != 1+3+5 {
		t.Errorf("size of an error = %d, want 9", got)
	}
}

// Replies of exactly maxReplyBytes leave room for the next request. Only a sum over the limit stops the rest.
func TestRepliesAtExactlyTheLimit(t *testing.T) {
	t.Parallel()
	var size atomic.Int64
	f := &fakeCap{tools: []Tool{{
		Definition: json.RawMessage(`{"name":"sized","inputSchema":{"type":"object"}}`),
		Call: func(context.Context, *Session, json.RawMessage) (string, error) {
			return strings.Repeat("x", int(size.Load())), nil
		},
	}}}
	e := capEnv(t, f)
	s := e.srv.session(e.open())
	req := func(id int64) jsonrpc.Message {
		return jsonrpc.NewRequest(id, "tools/call", json.RawMessage(`{"name":"sized"}`))
	}
	overhead := replySize(s.handleAll(context.Background(), []jsonrpc.Message{req(1)})[0])
	size.Store(int64(maxReplyBytes/2 - overhead))
	replies := s.handleAll(context.Background(), []jsonrpc.Message{req(1), req(2), req(3), req(4)})
	if got := replySize(replies[0]) + replySize(replies[1]); got != maxReplyBytes {
		t.Fatalf("two replies of %d bytes, want %d", got, maxReplyBytes)
	}
	for i, want := range []int{0, 0, 0, -32008} {
		if code(replies[i]) != want {
			t.Errorf("reply %d: code %d, want %d", i+1, code(replies[i]), want)
		}
	}
}

func TestScanners(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]int{
		"": 0, "x": 0, " x": 1, "\tx": 1, "\nx": 1, "\rx": 1, " \t\n\r": 4,
		"\vx": 0, "\fx": 0, "!x": 0, "\x1fx": 0, "\x08x": 0, "\x0ex": 0,
	} {
		if got := skipSpace([]byte(in), 0); got != want {
			t.Errorf("skipSpace(%q) = %d, want %d", in, got, want)
		}
	}
	for in, want := range map[string]int{
		`""`: 2, `"ab"x`: 4, `"\"x"`: 5, `"a\\b"`: 6, `"\\"`: 4, `"a\u0062"`: 9,
	} {
		if got := stringEnd([]byte(in), 0); got != want {
			t.Errorf("stringEnd(%s) = %d, want %d", in, got, want)
		}
	}
	for in, want := range map[string]int{
		`123`: 3, `-1.5e3,`: 6, `true}`: 4, `null]`: 4, "1\x20": 1, "1\t": 1, "1\n": 1, "1\r": 1,
		`"a,}"`: 5, `{"a":[1,{"b":"]}"}]}x`: 20, `[[],[[]]],`: 9,
	} {
		if got := valueEnd([]byte(in), 0); got != want {
			t.Errorf("valueEnd(%s) = %d, want %d", in, got, want)
		}
	}
	for in, want := range map[string]string{`"ab"`: "ab", `"\u0061b"`: "ab", `"a\nb"`: "a\nb", `"\\"`: `\`} {
		if got := string(jsonBytes([]byte(in))); got != want {
			t.Errorf("jsonBytes(%s) = %q, want %q", in, got, want)
		}
	}
}

// callParams runs on each call. Params with a few keys need no allocation but the name.
//
//nolint:paralleltest // AllocsPerRun counts the allocations of the whole process: a parallel test would add to them.
func TestCallParamsAllocations(t *testing.T) {
	params := json.RawMessage(`{"name":"echo","arguments":{"a":1},"_meta":{"progressToken":1}}`)
	if n := testing.AllocsPerRun(100, func() { _, _, _ = callParams(params) }); n > 1 {
		t.Errorf("%v allocations, want at most 1", n)
	}
}

package testmcp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/Altirix/switchboard/internal/jsonrpc"
)

// run starts a fake in this process and gives a function that sends one line and one that reads one message.
func run(t *testing.T, s *Server) (send func(string), read func() jsonrpc.Message, closeIn func()) {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	s.Out = outW
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.Serve(inR)
		_ = outW.Close()
	}()
	t.Cleanup(func() {
		_ = inW.Close()
		_ = outR.Close()
		<-done
	})
	sc := bufio.NewScanner(outR)
	sc.Buffer(make([]byte, 64<<10), 16<<20)
	send = func(line string) {
		if _, err := io.WriteString(inW, line+"\n"); err != nil {
			t.Fatal(err)
		}
	}
	read = func() jsonrpc.Message {
		if !sc.Scan() {
			t.Fatal("the fake wrote nothing")
		}
		msgs, _, err := jsonrpc.Parse(sc.Bytes())
		if err != nil {
			t.Fatal(err)
		}
		return msgs[0]
	}
	return send, read, func() { _ = inW.Close() }
}

func newServer(exit func(int)) *Server {
	return &Server{
		Getwd:   func() (string, error) { return "/work", nil },
		Environ: func() []string { return []string{"SWITCHBOARD_A=1", EnvVar + "=serve", "OTHER=2"} },
		Exit:    exit,
	}
}

func resultText(t *testing.T, m jsonrpc.Message) string {
	t.Helper()
	var r struct {
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(m.Result, &r); err != nil || len(r.Content) != 1 {
		t.Fatalf("result %+v: %v", m, err)
	}
	return r.Content[0].Text
}

func TestFake(t *testing.T) {
	t.Parallel()
	exited := make(chan int, 1)
	send, read, _ := run(t, newServer(func(c int) { exited <- c }))
	send(`not json`)
	send(`{"jsonrpc":"2.0","id":1,"result":{}}`) // a response that nobody asked for
	send(`{"jsonrpc":"1.0","id":1,"method":"ping"}`)
	send(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	send(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":[]}`)
	send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"v"}}`)
	if m := read(); !strings.Contains(string(m.Result), `"protocolVersion":"v"`) {
		t.Errorf("initialize = %s", m.Result)
	}
	send(`{"jsonrpc":"2.0","id":2,"method":"ping"}`)
	if m := read(); string(m.Result) != "{}" {
		t.Errorf("ping = %s", m.Result)
	}
	send(`{"jsonrpc":"2.0","id":3,"method":"tools/list"}`)
	if m := read(); strings.Count(string(m.Result), `"name"`) != 10 {
		t.Errorf("tools = %s", m.Result)
	}
	send(`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"whoami"}}`)
	var w Whoami
	if err := json.Unmarshal([]byte(resultText(t, read())), &w); err != nil || w.Dir != "/work" || len(w.Env) != 1 || w.Env["SWITCHBOARD_A"] != "1" || w.Inits != 1 {
		t.Errorf("whoami = %+v, %v", w, err)
	}
	send(`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"echo","arguments":{"x":1}}}`)
	if got := resultText(t, read()); got != `{"x":1}` {
		t.Errorf("echo = %q", got)
	}
	send(`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"notify"}}`)
	if m := read(); m.Method != "notifications/message" {
		t.Errorf("notify sent %+v", m)
	}
	if got := resultText(t, read()); got != "notified" {
		t.Errorf("notify = %q", got)
	}
	for _, body := range []string{
		`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"nothing"}}`,
		`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":[]}`,
		`{"jsonrpc":"2.0","id":7,"method":"resources/list"}`,
	} {
		send(body)
		if m := read(); m.Error == nil {
			t.Errorf("%s = %+v", body, m)
		}
	}
	send(`{"jsonrpc":"2.0","id":8,"method":"tools/call","params":{"name":"exit"}}`)
	if c := <-exited; c != 3 {
		t.Errorf("exit code %d", c)
	}
}

func TestFakeSlowAndAsk(t *testing.T) {
	t.Parallel()
	send, read, closeIn := run(t, newServer(nil))
	send(`{"jsonrpc":"2.0","id":"s","method":"tools/call","params":{"name":"slow","_meta":{"progressToken":"p"}}}`)
	if m := read(); m.Method != "notifications/progress" || !strings.Contains(string(m.Params), `"progressToken":"p"`) {
		t.Fatalf("progress = %+v", m)
	}
	send(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":"s"}}`)
	send(`{"jsonrpc":"2.0","id":"a","method":"tools/call","params":{"name":"ask"}}`)
	req := read()
	if req.Method != "roots/list" {
		t.Fatalf("ask sent %+v", req)
	}
	send(`{"jsonrpc":"2.0","id":` + string(req.ID) + `,"result":{"roots":[]}}`)
	if got := resultText(t, read()); !strings.Contains(got, `"roots":[]`) {
		t.Errorf("ask = %q", got)
	}
	// A slow call without a progress token, and an ask without an answer, both end when the input ends.
	send(`{"jsonrpc":"2.0","id":"s2","method":"tools/call","params":{"name":"slow"}}`)
	send(`{"jsonrpc":"2.0","id":"a2","method":"tools/call","params":{"name":"ask"}}`)
	if m := read(); m.Method != "roots/list" {
		t.Fatalf("second ask sent %+v", m)
	}
	closeIn()
	if got := resultText(t, read()); !strings.Contains(got, `"jsonrpc":""`) {
		t.Errorf("unanswered ask = %q", got)
	}
}

func TestFakeModes(t *testing.T) {
	t.Parallel()
	s := newServer(nil)
	s.Huge, s.Paged, s.BadInit = true, true, true
	s.Getwd = func() (string, error) { return "", errors.New("gone") }
	send, read, _ := run(t, s)
	send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`)
	if m := read(); m.Error == nil {
		t.Errorf("bad initialize = %+v", m)
	}
	send(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"whoami"}}`)
	if got := resultText(t, read()); len(got) < 2<<20 {
		t.Errorf("huge whoami of %d bytes", len(got))
	}
	cursor := ""
	var names int
	for range 5 {
		send(`{"jsonrpc":"2.0","id":3,"method":"tools/list","params":{"cursor":"` + cursor + `"}}`)
		var page struct {
			Tools      []json.RawMessage `json:"tools"`
			NextCursor string            `json:"nextCursor"`
		}
		if err := json.Unmarshal(read().Result, &page); err != nil {
			t.Fatal(err)
		}
		names += len(page.Tools)
		if cursor = page.NextCursor; cursor == "" {
			break
		}
	}
	if names != 10 {
		t.Errorf("pages gave %d tools, want 10", names)
	}
}

func TestFakeWhoamiOfAMissingDirectory(t *testing.T) {
	t.Parallel()
	s := newServer(nil)
	s.Getwd = func() (string, error) { return "", errors.New("gone") }
	send, read, _ := run(t, s)
	send(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"whoami"}}`)
	if got := resultText(t, read()); !strings.Contains(got, "error: gone") {
		t.Errorf("whoami = %q", got)
	}
}

func TestMainIfChildWithoutTheVariable(t *testing.T) {
	t.Parallel()
	MainIfChild() // It returns at once: the test binary has no EnvVar.
}

func TestFakeHangInitAndDeaf(t *testing.T) {
	t.Parallel()
	s := newServer(nil)
	deaf := make(chan struct{})
	s.HangInit, s.Deaf = true, func() { close(deaf) }
	send, read, _ := run(t, s)
	send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`)
	send(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"whoami"}}`)
	<-deaf
	// The fake reads on when Deaf returns. Initialize and the deaf call got no answer: ping is the first reply.
	send(`{"jsonrpc":"2.0","id":3,"method":"ping"}`)
	if m := read(); string(m.ID) != "3" {
		t.Errorf("first reply = %+v, want the ping", m)
	}
}

func TestDial(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "s.sock")
	var lc net.ListenConfig
	l, err := lc.Listen(context.Background(), "unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		if c, err := l.Accept(); err == nil {
			_, _ = io.WriteString(c, "hello\n")
			_ = c.Close()
		}
	}()
	send, read, _ := run(t, newServer(nil))
	send(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"dial","arguments":{"path":` + strconv.Quote(path) + `}}}`)
	if got := resultText(t, read()); got != "hello" {
		t.Errorf("dial = %q", got)
	}
	send(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"dial","arguments":{"path":"/nowhere.sock"}}}`)
	if m := read(); m.Error == nil {
		t.Errorf("dial to nowhere = %+v", m)
	}
}

func TestFakeGrowAddsAToolAndSaysThatTheListChanged(t *testing.T) {
	t.Parallel()
	send, read, _ := run(t, newServer(nil))

	send(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"grow","arguments":{"name":"extra"}}}`)
	changed, grown := read(), read()
	send(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	list := read()
	send(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"extra","arguments":{"a":1}}}`)
	called := read()

	if changed.Method != "notifications/tools/list_changed" || resultText(t, grown) != "grown" {
		t.Errorf("grow = %+v then %+v", changed, grown)
	}
	if !strings.Contains(string(list.Result), `"name":"extra"`) {
		t.Errorf("tools = %s", list.Result)
	}
	if got := resultText(t, called); got != `{"a":1}` {
		t.Errorf("extra = %q", got)
	}
}

func TestFakeGrowNeedsAName(t *testing.T) {
	t.Parallel()
	send, read, _ := run(t, newServer(nil))

	send(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"grow","arguments":{}}}`)

	if m := read(); m.Error == nil || m.Error.Code != jsonrpc.CodeInvalidParams {
		t.Errorf("grow without a name = %+v", m)
	}
}

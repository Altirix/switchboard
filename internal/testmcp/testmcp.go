// Package testmcp is a small fake MCP server for tests. It speaks JSON-RPC over stdio, one message a line.
//
// Tests start it as a child process by running their own test binary with EnvVar set: see MainIfChild.
//
// Tools:
//
//	whoami   the working directory, the SWITCHBOARD_ environment and the initialize count, as JSON text
//	echo     the arguments, as JSON text
//	notify   sends notifications/message, then answers
//	slow     sends a progress notification when the call has a progress token, then waits for its cancellation
//	ask      sends roots/list to the client and answers with the client's response
//	exit     the server exits with code 3
//	write    writes the file "path", relative to the working directory, with "content"
//	dial     connects to the unix socket "path" and answers with the first line that it reads
//
// With ModeSidecar, it is not an MCP server but a sidecar: see Sidecar.
package testmcp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"github.com/Altirix/switchboard/internal/jsonrpc"
)

// EnvVar makes a test binary run the fake server instead of its tests.
const EnvVar = "SWITCHBOARD_TEST_MCP"

// Mode values for EnvVar. ModeNoise writes a line that is not JSON before it starts. ModeHuge answers whoami with a
// line of 2 MiB. ModeStubborn ignores SIGTERM and does not exit when its input ends. ModePaged gives tools/list in
// pages of two tools. ModeBadInit answers initialize with an error. ModeHangInit does not answer initialize, except
// in the gateway's probe. ModeDeaf stops reading its input at the first tools/call, until SIGTERM.
const (
	ModeServe    = "serve"
	ModeNoise    = "noise"
	ModeHuge     = "huge"
	ModeStubborn = "stubborn"
	ModePaged    = "paged"
	ModeBadInit  = "badinit"
	ModeHangInit = "hanginit"
	ModeDeaf     = "deaf"
	ModeSidecar  = "sidecar"
)

// SocketVar names the socket of a sidecar in ModeSidecar. When StubbornVar is set too, the sidecar ignores SIGTERM.
const (
	SocketVar   = "SWITCHBOARD_TEST_SOCKET"
	StubbornVar = "SWITCHBOARD_TEST_STUBBORN"
)

// exit ends a child process without the race detector's end of run, which sleeps a second at each exit
// (GORACE atexit_sleep_ms). A gateway starts a child for each kind at its probe, so the sleep made each test that
// makes a gateway seconds slower. The fake's own tests run it in the test process, with the race detector.
func exit(code int) { syscall.Exit(code) }

// MainIfChild runs the fake server and exits when EnvVar is set. Call it first in TestMain.
//
// A test binary that a test binary started, without EnvVar, exits at once. Without this guard, a bug or a mutant
// that drops the child's environment makes each child run every test again: a fork bomb.
func MainIfChild() {
	mode := os.Getenv(EnvVar)
	if mode == "" {
		if startedBySelf() {
			_, _ = fmt.Fprintln(os.Stderr, "testmcp: a test binary started itself without "+EnvVar+": stopping, to prevent recursion")
			exit(97)
		}
		return
	}
	if mode == ModeSidecar {
		exit(Sidecar(os.Getenv(SocketVar)))
	}
	if mode == ModeNoise {
		_, _ = fmt.Fprintln(os.Stdout, "starting up, not JSON")
	}
	term := make(chan os.Signal, 1)
	if mode == ModeStubborn {
		signal.Notify(term, syscall.SIGTERM)
	}
	s := &Server{
		Out: os.Stdout, Getwd: os.Getwd, Environ: os.Environ, Exit: exit,
		Huge: mode == ModeHuge, Paged: mode == ModePaged, BadInit: mode == ModeBadInit,
		HangInit: mode == ModeHangInit && os.Getenv("SWITCHBOARD_PROBE") == "",
	}
	if mode == ModeDeaf {
		s.Deaf = func() {
			signal.Notify(term, syscall.SIGTERM)
			<-term
			exit(0)
		}
	}
	s.Serve(os.Stdin)
	if mode == ModeStubborn {
		// Wait for ever: only SIGKILL ends a stubborn server.
		for range term {
		}
	}
	exit(0)
}

// startedBySelf reports whether the parent process runs the same executable as this process.
func startedBySelf() bool {
	// The fuzzer runs its workers as children of the test binary. They are not recursion.
	if slices.ContainsFunc(os.Args, func(a string) bool { return strings.HasPrefix(a, "-test.fuzzworker") }) {
		return false
	}
	self, err := os.Readlink("/proc/self/exe")
	if err != nil {
		return false
	}
	parent, err := os.Readlink(fmt.Sprintf("/proc/%d/exe", os.Getppid()))
	return err == nil && parent == self
}

// Server is the fake. Its fields are the outside world, so a test can run it in the same process.
type Server struct {
	Out     io.Writer
	Getwd   func() (string, error)
	Environ func() []string
	Exit    func(code int)
	Huge    bool
	Paged   bool
	BadInit bool
	// HangInit leaves initialize without an answer.
	HangInit bool
	// Deaf, when set, runs on each tools/call before the fake reads its next line. The fake reads nothing until it
	// returns.
	Deaf func()

	writeMu sync.Mutex
	mu      sync.Mutex
	inits   int
	nextID  int64
	// inEnded is set when the input has ended. A slow or ask call that starts later answers at once: nothing would
	// ever end its wait.
	inEnded bool
	slow    map[string]chan struct{}
	asked   map[string]chan jsonrpc.Message
}

// Serve reads messages until in ends.
func (s *Server) Serve(in io.Reader) {
	s.slow = map[string]chan struct{}{}
	s.asked = map[string]chan jsonrpc.Message{}
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 64<<10), 16<<20)
	var wg sync.WaitGroup
	for sc.Scan() {
		msgs, _, _ := jsonrpc.Parse(sc.Bytes()) // A line that is not JSON gives no message.
		for _, m := range msgs {
			if s.Deaf != nil && m.Method == "tools/call" {
				s.Deaf()
				continue
			}
			wg.Go(func() { s.handle(m) })
		}
	}
	s.mu.Lock()
	s.inEnded = true
	for _, ch := range s.slow {
		close(ch)
	}
	s.slow = map[string]chan struct{}{}
	for _, ch := range s.asked {
		deliver(ch, jsonrpc.Message{})
	}
	s.mu.Unlock()
	wg.Wait()
}

func (s *Server) send(m jsonrpc.Message) {
	b, err := jsonrpc.Encode([]jsonrpc.Message{m}, false)
	if err != nil {
		panic(err)
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, _ = s.Out.Write(append(b, '\n'))
}

func (s *Server) reply(id json.RawMessage, result any) {
	s.send(jsonrpc.Message{JSONRPC: jsonrpc.Version, ID: id, Result: mustJSON(result)})
}

// mustJSON encodes v. The fake encodes only values that it builds itself, so an error is a bug.
func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

func (s *Server) handle(m jsonrpc.Message) {
	switch m.Kind() {
	case jsonrpc.Response:
		s.mu.Lock()
		ch := s.asked[jsonrpc.IDKey(m.ID)]
		s.mu.Unlock()
		if ch != nil {
			deliver(ch, m)
		}
	case jsonrpc.Notification:
		s.notification(m)
	case jsonrpc.Request:
		s.request(m)
	default:
	}
}

// deliver puts m in a channel of size one, or drops it when the channel is full.
func deliver(ch chan jsonrpc.Message, m jsonrpc.Message) {
	select {
	case ch <- m:
	default:
	}
}

func (s *Server) notification(m jsonrpc.Message) {
	if m.Method != "notifications/cancelled" {
		return
	}
	var p struct {
		RequestID json.RawMessage `json:"requestId"`
	}
	if json.Unmarshal(m.Params, &p) != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if ch, ok := s.slow[jsonrpc.IDKey(p.RequestID)]; ok {
		close(ch)
		delete(s.slow, jsonrpc.IDKey(p.RequestID))
	}
}

func (s *Server) request(m jsonrpc.Message) {
	switch m.Method {
	case "initialize":
		if s.BadInit {
			s.send(jsonrpc.NewError(m.ID, jsonrpc.CodeInternalError, "cannot start"))
			return
		}
		if s.HangInit {
			return
		}
		s.mu.Lock()
		s.inits++
		s.mu.Unlock()
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(m.Params, &p)
		s.reply(m.ID, map[string]any{
			"protocolVersion": p.ProtocolVersion,
			"capabilities":    map[string]any{"tools": map[string]any{}, "logging": map[string]any{}},
			"serverInfo":      map[string]any{"name": "testmcp", "version": "1"},
		})
	case "ping":
		s.reply(m.ID, map[string]any{})
	case "tools/list":
		s.reply(m.ID, s.toolsPage(m.Params))
	case "tools/call":
		s.call(m)
	default:
		s.send(jsonrpc.NewError(m.ID, jsonrpc.CodeMethodNotFound, "no method "+m.Method))
	}
}

// toolsPage gives all tools, or in ModePaged the page that the cursor names: "" for the first, then "2", "4".
func (s *Server) toolsPage(params json.RawMessage) map[string]any {
	names := []string{"whoami", "echo", "notify", "slow", "ask", "exit", "write", "dial", "check"}
	tools := make([]map[string]any, 0, len(names))
	for _, n := range names {
		tools = append(tools, map[string]any{"name": n, "inputSchema": map[string]any{"type": "object"}})
	}
	if !s.Paged {
		return map[string]any{"tools": tools}
	}
	var p struct {
		Cursor string `json:"cursor"`
	}
	_ = json.Unmarshal(params, &p)
	start := 0
	_, _ = fmt.Sscan(p.Cursor, &start)
	end := min(start+2, len(tools))
	page := map[string]any{"tools": tools[start:end]}
	if end < len(tools) {
		page["nextCursor"] = strconv.Itoa(end)
	}
	return page
}

// text makes the result of a tool call that returns one text block.
func text(text string) map[string]any {
	return map[string]any{"content": []map[string]any{{"type": "text", "text": text}}}
}

func (s *Server) call(m jsonrpc.Message) {
	var p struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
		Meta      struct {
			ProgressToken json.RawMessage `json:"progressToken"`
		} `json:"_meta"`
	}
	if json.Unmarshal(m.Params, &p) != nil {
		s.send(jsonrpc.NewError(m.ID, jsonrpc.CodeInvalidParams, "bad params"))
		return
	}
	switch p.Name {
	case "whoami":
		s.reply(m.ID, text(s.whoami()))
	case "echo":
		s.reply(m.ID, text(string(p.Arguments)))
	case "notify":
		s.send(jsonrpc.NewNotification("notifications/message", json.RawMessage(`{"level":"info","data":"hello"}`)))
		s.reply(m.ID, text("notified"))
	case "slow":
		s.slowCall(m.ID, p.Meta.ProgressToken)
	case "ask":
		s.ask(m.ID)
	case "exit":
		s.Exit(3)
	case "write":
		s.write(m.ID, p.Arguments)
	case "dial":
		s.dial(m.ID, p.Arguments)
	case "check":
		s.check(m.ID, p.Arguments)
	default:
		s.send(jsonrpc.NewError(m.ID, jsonrpc.CodeInvalidParams, "no tool "+p.Name))
	}
}

// check is a check, such as a DRC, of a unit. It fails when <path>/FAIL is in the work directory.
func (s *Server) check(id, args json.RawMessage) {
	var a struct {
		Unit string `json:"unit"`
		Path string `json:"path"`
	}
	dir, err := s.Getwd()
	if err == nil {
		err = json.Unmarshal(args, &a)
	}
	if err != nil {
		s.send(jsonrpc.NewError(id, jsonrpc.CodeInternalError, err.Error()))
		return
	}
	if _, err := os.Stat(filepath.Join(dir, a.Path, "FAIL")); err == nil {
		r := text("2 errors in " + a.Unit)
		r["isError"] = true
		s.reply(id, r)
		return
	}
	s.reply(id, text("no errors in "+a.Unit))
}

func (s *Server) write(id, args json.RawMessage) {
	var a struct {
		Path    string `json:"path"`
		Content string `json:"content"`
	}
	dir, err := s.Getwd()
	if err == nil {
		err = json.Unmarshal(args, &a)
	}
	if err == nil {
		path := filepath.Join(dir, a.Path)
		if err = os.MkdirAll(filepath.Dir(path), 0o700); err == nil {
			err = os.WriteFile(path, []byte(a.Content), 0o600)
		}
	}
	if err != nil {
		s.send(jsonrpc.NewError(id, jsonrpc.CodeInternalError, err.Error()))
		return
	}
	s.reply(id, text("written"))
}

func (s *Server) dial(id, args json.RawMessage) {
	var a struct {
		Path string `json:"path"`
	}
	line, err := "", json.Unmarshal(args, &a)
	if err == nil {
		var c net.Conn
		var d net.Dialer
		if c, err = d.DialContext(context.Background(), "unix", a.Path); err == nil {
			line, err = bufio.NewReader(c).ReadString('\n')
			_ = c.Close()
		}
	}
	if err != nil {
		s.send(jsonrpc.NewError(id, jsonrpc.CodeInternalError, err.Error()))
		return
	}
	s.reply(id, text(strings.TrimSpace(line)))
}

// Sidecar listens on the unix socket at path and writes "sidecar <pid>" to each connection, until SIGTERM. It
// gives the exit code: 0 after SIGTERM, 4 when it cannot listen. With StubbornVar set, only SIGKILL ends it.
func Sidecar(path string) int {
	term := make(chan os.Signal, 1)
	signal.Notify(term, syscall.SIGTERM)
	var lc net.ListenConfig
	l, err := lc.Listen(context.Background(), "unix", path)
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "sidecar:", err)
		return 4
	}
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			_, _ = fmt.Fprintf(c, "sidecar %d\n", os.Getpid())
			_ = c.Close()
		}
	}()
	<-term
	if os.Getenv(StubbornVar) != "" {
		for range term {
		}
	}
	_ = l.Close()
	return 0
}

// Whoami is what the whoami tool returns, as JSON.
type Whoami struct {
	Dir   string            `json:"dir"`
	Env   map[string]string `json:"env"`
	Inits int               `json:"inits"`
}

func (s *Server) whoami() string {
	dir, err := s.Getwd()
	if err != nil {
		dir = "error: " + err.Error()
	}
	env := map[string]string{}
	for _, kv := range s.Environ() {
		k, v, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(k, "SWITCHBOARD_") && k != EnvVar {
			env[k] = v
		}
	}
	s.mu.Lock()
	w := Whoami{Dir: dir, Env: env, Inits: s.inits}
	s.mu.Unlock()
	if s.Huge {
		w.Dir = strings.Repeat("x", 2<<20)
	}
	return string(mustJSON(w))
}

func (s *Server) slowCall(id, token json.RawMessage) {
	ch := make(chan struct{})
	s.mu.Lock()
	if s.inEnded {
		close(ch)
	} else {
		s.slow[jsonrpc.IDKey(id)] = ch
	}
	s.mu.Unlock()
	if len(token) > 0 {
		params := mustJSON(map[string]any{"progressToken": token, "progress": 1, "total": 2})
		s.send(jsonrpc.NewNotification("notifications/progress", params))
	}
	<-ch
}

func (s *Server) ask(id json.RawMessage) {
	s.mu.Lock()
	s.nextID++
	req := jsonrpc.NewRequest(1000+s.nextID, "roots/list", nil)
	ch := make(chan jsonrpc.Message, 1)
	if s.inEnded {
		ch <- jsonrpc.Message{}
	} else {
		s.asked[jsonrpc.IDKey(req.ID)] = ch
	}
	s.mu.Unlock()
	s.send(req)
	resp := <-ch
	s.reply(id, text(string(mustJSON(resp))))
}

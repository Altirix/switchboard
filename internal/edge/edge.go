// Package edge is the edge role: one MCP endpoint in front of several MCP servers (docs/edge.md). It joins the tools
// of the servers of a path, hides the denied ones, limits and logs the calls, and counts them.
//
// It decides no access: only the reverse proxy in front of it can connect, and that has asked the hub already
// (docs/gateway.md, section 10.4). It serves tools only, and it keeps nothing for a client.
package edge

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Altirix/switchboard/internal/guard"
	"github.com/Altirix/switchboard/internal/jsonrpc"
	"github.com/Altirix/switchboard/internal/logtext"
)

const (
	serverName = "switchboard-edge"
	// maxBody bounds a request.
	maxBody = 4 << 20
	// maxName bounds the name of a client or a tool in the logs and the metrics.
	maxName = 128
	// otherTool stands for a tool that its server does not list, so that a client cannot make a metric of any name.
	otherTool = "_OTHER"

	headerSession = "Mcp-Session-Id"
	headerVersion = "Mcp-Protocol-Version"
	headerMethod  = "Mcp-Method"
	headerName    = "Mcp-Name"
	headerClient  = "X-Mcp-Client"
	headerScope   = "X-Switchboard-Scope"
	headerUser    = "X-Switchboard-User"

	// codeRateLimited is the error of a client that makes too many requests.
	codeRateLimited = -32000
)

// Options are the parts that the caller gives.
type Options struct {
	Log *slog.Logger
	// Version is the version of this program.
	Version string
	// Now is the clock. The default is time.Now.
	Now func() time.Time
}

// Edge serves the paths of a config.
type Edge struct {
	cfg     Config
	opt     Options
	servers map[string]*server
	limits  limiter
	metrics *metrics
}

// New makes an edge. It connects to a server at the first request that needs it.
func New(cfg Config, opt Options) *Edge {
	opt.Log = cmp.Or(opt.Log, slog.New(slog.DiscardHandler))
	if opt.Now == nil {
		opt.Now = time.Now
	}
	e := &Edge{cfg: cfg, opt: opt, servers: map[string]*server{}, metrics: newMetrics()}
	client := newClient()
	for name, sc := range cfg.Servers {
		e.servers[name] = &server{
			name: name, url: sc.URL, deny: sc.Deny, version: opt.Version, client: client, metrics: e.metrics, opening: make(chan struct{}, 1),
		}
	}
	return e
}

// Metrics is the handler of the metrics listener.
func (e *Edge) Metrics() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", e.metrics)
	return mux
}

// Handler is the handler of the listener l.
func (e *Edge) Handler(l Listener) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { e.serve(w, r, l) })
}

// request is one request of a client.
type request struct {
	path string
	cfg  PathConfig
	// client is the caller, as the listener or its reverse proxy names it. scope and user are for the log only.
	client, scope, user string
	// modern is a request of a version with no handshake.
	modern bool
	msg    jsonrpc.Message
}

func (e *Edge) serve(w http.ResponseWriter, r *http.Request, l Listener) {
	cfg, ok := e.cfg.Paths[r.URL.Path]
	if !ok {
		http.NotFound(w, r)
		return
	}
	if o := r.Header.Get("Origin"); o != "" && !slices.Contains(e.cfg.AllowedOrigins, o) {
		http.Error(w, "origin not allowed", http.StatusForbidden)
		return
	}
	req := request{
		// The path is one of the config. Clean says so to CodeQL.
		path: logtext.Clean(r.URL.Path), cfg: cfg, client: cmp.Or(l.Client, logtext.Bound(r.Header.Get(headerClient), maxName)),
		scope: logtext.Bound(r.Header.Get(headerScope), maxName), user: logtext.Bound(r.Header.Get(headerUser), maxName),
	}
	if req.client == "" {
		http.Error(w, "the reverse proxy names no client in X-MCP-Client", http.StatusForbidden)
		return
	}
	if r.Method != http.MethodPost {
		// There is no session to end, and no stream of the server's own messages.
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "use POST", http.StatusMethodNotAllowed)
		return
	}
	body, err := guard.ReadAll(http.MaxBytesReader(w, r.Body, maxBody), maxBody)
	if err != nil {
		http.Error(w, "cannot read the request", http.StatusRequestEntityTooLarge)
		return
	}
	msgs, batch, err := jsonrpc.Parse(body)
	if err != nil {
		write(w, http.StatusBadRequest, jsonrpc.NewError(nil, jsonrpc.CodeParseError, "the request is not JSON-RPC"))
		return
	}
	if batch || msgs[0].Kind() == jsonrpc.Invalid {
		write(w, http.StatusBadRequest, jsonrpc.NewError(nil, jsonrpc.CodeInvalidRequest, "send one JSON-RPC message"))
		return
	}
	req.msg = msgs[0]
	if req.msg.Kind() != jsonrpc.Request {
		// No notification of a client changes anything here, and the edge sends no request that a client could answer.
		w.WriteHeader(http.StatusAccepted)
		return
	}
	e.answer(w, r, req)
}

// answer answers a request.
func (e *Edge) answer(w http.ResponseWriter, r *http.Request, req request) {
	if problem := checkVersion(r.Header, &req); problem != nil {
		write(w, http.StatusBadRequest, *problem)
		return
	}
	if ok, wait := e.limits.allow(limitKey{req.path, req.client}, req.cfg.RequestsPerMinute, e.opt.Now()); !ok {
		e.metrics.refused(req.path, req.client, "rate-limit")
		write(w, http.StatusOK, jsonrpc.NewError(req.msg.ID, codeRateLimited, fmt.Sprintf(
			"too many requests: at most %d each minute. Try again in %d s", req.cfg.RequestsPerMinute, int(wait/time.Second)+1)))
		return
	}
	reply, ok := e.dispatch(r.Context(), req)
	switch {
	case !ok:
		// The client went away.
		return
	case req.modern && reply.Error != nil && reply.Error.Code == jsonrpc.CodeMethodNotFound:
		write(w, http.StatusNotFound, reply)
	default:
		write(w, http.StatusOK, reply)
	}
}

// dispatch runs the method of a request. It reports false when the client went away.
func (e *Edge) dispatch(ctx context.Context, req request) (jsonrpc.Message, bool) {
	switch {
	case req.msg.Method == "initialize" && !req.modern:
		return e.initialize(ctx, req), true
	case req.msg.Method == "server/discover" && req.modern:
		return e.discover(ctx, req), true
	case req.msg.Method == "ping" && !req.modern:
		return result(req, map[string]any{}), true
	case req.msg.Method == "tools/list":
		return e.listTools(ctx, req), true
	case req.msg.Method == "tools/call":
		return e.callTool(ctx, req)
	}
	return jsonrpc.NewError(req.msg.ID, jsonrpc.CodeMethodNotFound, "this endpoint has tools only: no such method"), true
}

// initialize answers the handshake of the 2025 versions. There is no session id, because there is no session.
func (e *Edge) initialize(ctx context.Context, req request) jsonrpc.Message {
	var p struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	if json.Unmarshal(req.msg.Params, &p) != nil {
		return jsonrpc.NewError(req.msg.ID, jsonrpc.CodeInvalidParams, "initialize needs params")
	}
	res := map[string]any{"protocolVersion": negotiate(p.ProtocolVersion), "capabilities": capabilities(), "serverInfo": e.info()}
	e.addInstructions(ctx, req, res)
	return result(req, res)
}

// discover answers server/discover of the versions with no handshake.
func (e *Edge) discover(ctx context.Context, req request) jsonrpc.Message {
	res := map[string]any{"supportedVersions": supportedVersions(), "capabilities": capabilities()}
	e.addInstructions(ctx, req, res)
	return e.complete(req, res)
}

func capabilities() map[string]any { return map[string]any{"tools": struct{}{}} }

func (e *Edge) info() map[string]string {
	return map[string]string{"name": serverName, "version": e.opt.Version}
}

// complete makes a result of a version with no handshake that a client may not cache.
func (e *Edge) complete(req request, res map[string]any) jsonrpc.Message {
	res["resultType"] = "complete"
	res["ttlMs"] = 0
	res["cacheScope"] = "private"
	res["_meta"] = map[string]any{metaServerInfo: e.info()}
	return result(req, res)
}

// each runs do for each server of the path at the same time, and waits for all.
func (e *Edge) each(ctx context.Context, req request, do func(ctx context.Context, i int, s *server) error) (failed int) {
	ctx, cancel := context.WithTimeout(ctx, openTimeout)
	defer cancel()
	errs := make([]error, len(req.cfg.Servers))
	var wg sync.WaitGroup
	for i, name := range req.cfg.Servers {
		wg.Go(func() { errs[i] = do(ctx, i, e.servers[name]) })
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			failed++
			e.opt.Log.Warn("server left out", "path", req.path, "server", req.cfg.Servers[i], "error", logtext.Clean(err.Error()))
		}
	}
	return failed
}

// addInstructions joins the instructions of the servers of the path. A server that is down is left out.
func (e *Edge) addInstructions(ctx context.Context, req request, res map[string]any) {
	texts := make([]string, len(req.cfg.Servers))
	e.each(ctx, req, func(ctx context.Context, i int, s *server) error {
		sess, err := s.session(ctx)
		if err != nil {
			return err
		}
		texts[i] = sess.instructions
		if texts[i] != "" && len(texts) > 1 {
			texts[i] = "# " + s.name + "\n\n" + texts[i]
		}
		return nil
	})
	texts = slices.DeleteFunc(texts, func(s string) bool { return s == "" })
	if len(texts) > 0 {
		res["instructions"] = strings.Join(texts, "\n\n")
	}
}

// listTools joins the tools of the servers of the path, in the order of the config. A server that is down is left out,
// but when no server answers, the client gets an error.
func (e *Edge) listTools(ctx context.Context, req request) jsonrpc.Message {
	lists := make([][]tool, len(req.cfg.Servers))
	failed := e.each(ctx, req, func(ctx context.Context, i int, s *server) error {
		var err error
		lists[i], err = s.list(ctx)
		return err
	})
	if failed == len(lists) {
		return jsonrpc.NewError(req.msg.ID, jsonrpc.CodeInternalError, "no server of this endpoint gives an answer")
	}
	tools := []tool{}
	for i, list := range lists {
		for _, t := range list {
			if len(lists) > 1 {
				t["name"], _ = json.Marshal(req.cfg.Servers[i] + "_" + t.name()) // A string always encodes.
			}
			tools = append(tools, t)
		}
	}
	if !req.modern {
		return result(req, map[string]any{"tools": tools})
	}
	return e.complete(req, map[string]any{"tools": tools})
}

// result makes the answer to a request.
func result(req request, res any) jsonrpc.Message {
	m, err := jsonrpc.NewResult(req.msg.ID, res)
	if err != nil {
		return jsonrpc.NewError(req.msg.ID, jsonrpc.CodeInternalError, "cannot encode the answer")
	}
	return m
}

func write(w http.ResponseWriter, status int, m jsonrpc.Message) {
	b, err := jsonrpc.Encode([]jsonrpc.Message{m}, false)
	if err != nil {
		http.Error(w, "cannot encode the answer", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_, _ = w.Write(b)
}

// noAnswer is the text for a client when a server gives no answer. The log has the reason.
func noAnswer(server string, timeout time.Duration, err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Sprintf("the server %s gave no answer in %s", server, timeout)
	}
	return fmt.Sprintf("the server %s gave no answer", server)
}

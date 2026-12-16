// Package mcptest is a small MCP client for tests that drive a gateway over HTTP.
package mcptest

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/Altirix/switchboard/internal/jsonrpc"
)

// InitBody is an initialize request of the client "Tester Bot".
const InitBody = `{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"Tester Bot","version":"1"}}}`

// Client talks to one gateway.
type Client struct {
	T    testing.TB
	Base string
	HTTP *http.Client
}

// do sends a request to /<project>/mcp plus query, with the session id when it is not empty. A request with a
// body sends it as JSON.
func (c *Client) do(method, project, query, sid string, body io.Reader) *http.Response {
	c.T.Helper()
	req, err := http.NewRequestWithContext(context.Background(), method, c.Base+"/"+project+"/mcp"+query, body)
	if err != nil {
		c.T.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
	}
	if sid != "" {
		req.Header.Set("Mcp-Session-Id", sid)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		c.T.Fatal(err)
	}
	return resp
}

// Post sends a body to /<project>/mcp plus query, with the session id when it is not empty.
func (c *Client) Post(project, query, sid, body string) (int, http.Header, []jsonrpc.Message) {
	c.T.Helper()
	resp := c.do(http.MethodPost, project, query, sid, strings.NewReader(body))
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	msgs, _, _ := jsonrpc.Parse(b)
	return resp.StatusCode, resp.Header, msgs
}

// Open starts a session of a project. query is added to the address, such as "?branch=agent/x".
func (c *Client) Open(project, query string) string {
	c.T.Helper()
	status, h, msgs := c.Post(project, query, "", InitBody)
	if status != http.StatusOK || h.Get("Mcp-Session-Id") == "" {
		c.T.Fatalf("initialize: %d %+v", status, msgs)
	}
	return h.Get("Mcp-Session-Id")
}

// Call runs a tool and gives its text and whether it is an error.
func (c *Client) Call(project, sid, tool, args string) (string, bool) {
	c.T.Helper()
	texts, isErr := c.CallAll(project, sid, tool, args)
	return texts[0], isErr
}

// CallAll runs a tool and gives the text of each content block, such as the gateway's notices after the tool's own.
func (c *Client) CallAll(project, sid, tool, args string) ([]string, bool) {
	c.T.Helper()
	_, _, msgs := c.Post(project, "", sid, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"`+tool+`","arguments":`+args+`}}`)
	if len(msgs) != 1 {
		c.T.Fatalf("%s: %d replies", tool, len(msgs))
	}
	if msgs[0].Error != nil {
		return []string{msgs[0].Error.Message}, true
	}
	var r struct {
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
		IsError bool `json:"isError"`
	}
	if err := json.Unmarshal(msgs[0].Result, &r); err != nil || len(r.Content) == 0 {
		c.T.Fatalf("%s: result %s", tool, msgs[0].Result)
	}
	texts := make([]string, len(r.Content))
	for i, b := range r.Content {
		texts[i] = b.Text
	}
	return texts, r.IsError
}

// OK runs a tool that must succeed, and gives its text.
func (c *Client) OK(project, sid, tool, args string) string {
	c.T.Helper()
	out, isErr := c.Call(project, sid, tool, args)
	if isErr {
		c.T.Fatalf("%s %s: %s", tool, args, out)
	}
	return out
}

// End deletes a session. The gateway answers when the end path is done.
func (c *Client) End(project, sid string) {
	c.T.Helper()
	_ = c.do(http.MethodDelete, project, "", sid, nil).Body.Close()
}

// Status gives a capability's part of workspace_status.
func (c *Client) Status(project, sid, capability string) map[string]any {
	c.T.Helper()
	var st struct {
		Capabilities map[string]map[string]any `json:"capabilities"`
	}
	if err := json.Unmarshal([]byte(c.OK(project, sid, "workspace_status", `{}`)), &st); err != nil {
		c.T.Fatal(err)
	}
	return st.Capabilities[capability]
}

// LogBuffer is a log destination that many goroutines may write.
type LogBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *LogBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *LogBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

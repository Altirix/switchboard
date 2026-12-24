package gateway

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/Altirix/switchboard/internal/jsonrpc"
)

// CallServer calls a tool of the session's own server, for a capability, such as a check before a submit. It skips
// the CallCheckers: the config, not the agent, names the tool. It gives the result's text, and whether the server
// marked the result as an error.
func (s *Session) CallServer(ctx context.Context, tool string, args json.RawMessage) (string, bool, error) {
	params, err := json.Marshal(map[string]any{"name": tool, "arguments": args})
	if err != nil {
		return "", false, err
	}
	id, err := json.Marshal("switchboard-" + rand.Text())
	if err != nil {
		return "", false, err
	}
	resp := s.forward(ctx, jsonrpc.Message{JSONRPC: "2.0", ID: id, Method: "tools/call", Params: params}, nil)
	if resp.Error != nil {
		return "", false, fmt.Errorf("the server's tool %s failed: %s", tool, resp.Error.Message)
	}
	var r struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		IsError bool `json:"isError"`
	}
	if err := json.Unmarshal(resp.Result, &r); err != nil {
		return "", false, errors.New("the server's tool " + tool + " gave a result that is not a tool result")
	}
	var texts []string
	for _, c := range r.Content {
		if c.Type == "text" {
			texts = append(texts, c.Text)
		}
	}
	return strings.Join(texts, "\n"), r.IsError, nil
}

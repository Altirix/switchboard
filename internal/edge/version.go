package edge

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"slices"
	"strings"

	"github.com/Altirix/switchboard/internal/jsonrpc"
)

// This file tells the two generations of MCP apart. A client of the 2025 versions starts with initialize. From version
// 2026-07-28 on there is no handshake: each request names its version, in its _meta and in a header.

// modernVersion is the version with no handshake that the edge speaks.
const modernVersion = "2026-07-28"

// legacyVersions are the versions with a handshake that the edge speaks, newest first.
var legacyVersions = []string{"2025-11-25", "2025-06-18"}

// The keys of _meta, and the error codes, of version 2026-07-28.
const (
	metaVersion      = "io.modelcontextprotocol/protocolVersion"
	metaCapabilities = "io.modelcontextprotocol/clientCapabilities"
	metaServerInfo   = "io.modelcontextprotocol/serverInfo"

	codeHeaderMismatch     = -32020
	codeUnsupportedVersion = -32022
)

func supportedVersions() []string { return append([]string{modernVersion}, legacyVersions...) }

// negotiate gives the client's version when the edge speaks it, else the newest with a handshake.
func negotiate(v string) string {
	if slices.Contains(legacyVersions, v) {
		return v
	}
	return legacyVersions[0]
}

// checkVersion finds the generation of a request and checks its headers. It gives the error for the client, or nil.
func checkVersion(h http.Header, req *request) *jsonrpc.Message {
	refuse := func(code int, message string) *jsonrpc.Message {
		m := jsonrpc.NewError(req.msg.ID, code, message)
		return &m
	}
	var p struct {
		Name string                     `json:"name"`
		Meta map[string]json.RawMessage `json:"_meta"`
	}
	if len(req.msg.Params) > 0 && json.Unmarshal(req.msg.Params, &p) != nil {
		return refuse(jsonrpc.CodeInvalidParams, "the params are not valid")
	}
	var meta string
	if raw, ok := p.Meta[metaVersion]; ok && json.Unmarshal(raw, &meta) != nil {
		return refuse(jsonrpc.CodeInvalidParams, "the protocol version in _meta is not a string")
	}
	header := h.Get(headerVersion)
	if meta == "" && (req.msg.Method == "initialize" || header == "" || slices.Contains(legacyVersions, header)) {
		return nil
	}
	req.modern = true
	version := header
	if version == "" {
		version = meta
	}
	switch {
	case version != modernVersion:
		m := refuse(codeUnsupportedVersion, "the edge does not speak this protocol version")
		m.Error.Data, _ = json.Marshal(map[string]any{"supported": supportedVersions(), "requested": version}) // It always encodes.
		return m
	case header != meta:
		return refuse(codeHeaderMismatch, "the header MCP-Protocol-Version and the version in _meta differ")
	case h.Get(headerMethod) != req.msg.Method:
		return refuse(codeHeaderMismatch, "the header Mcp-Method and the method differ")
	case req.msg.Method == "tools/call" && decodeHeader(h.Get(headerName)) != p.Name:
		return refuse(codeHeaderMismatch, "the header Mcp-Name and the name of the tool differ")
	case p.Meta[metaCapabilities] == nil:
		return refuse(jsonrpc.CodeInvalidParams, "_meta has no "+metaCapabilities)
	}
	return nil
}

// decodeHeader decodes a header value that may be in the form =?base64?...?=. A bad one stays as it is.
func decodeHeader(v string) string {
	if inner, ok := strings.CutPrefix(v, "=?base64?"); ok {
		if inner, ok = strings.CutSuffix(inner, "?="); ok {
			if b, err := base64.StdEncoding.DecodeString(inner); err == nil {
				return string(b)
			}
		}
	}
	return v
}

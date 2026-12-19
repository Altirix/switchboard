// Package jsonrpc reads and writes the JSON-RPC 2.0 messages that MCP uses (docs/design.md, section 6.2).
//
// The package is pure: no I/O, no clock, no randomness. It keeps params, results and ids as raw JSON, so the
// gateway can pass messages through without a change.
package jsonrpc

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
)

// Version is the only JSON-RPC version.
const Version = "2.0"

// The error codes of JSON-RPC 2.0.
const (
	CodeParseError     = -32700
	CodeInvalidRequest = -32600
	CodeMethodNotFound = -32601
	CodeInvalidParams  = -32602
	CodeInternalError  = -32603
)

// Kind tells what a message is.
type Kind int

// The kinds of message. Invalid is the zero value.
const (
	Invalid Kind = iota
	Request
	Notification
	Response
)

func (k Kind) String() string {
	switch k {
	case Request:
		return "request"
	case Notification:
		return "notification"
	case Response:
		return "response"
	default:
		return "invalid"
	}
}

// Message is one JSON-RPC message. A request has Method and ID. A notification has Method and no ID. A response has
// ID and one of Result or Error.
type Message struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *Error          `json:"error,omitempty"`
}

// Error is the error object of a response.
type Error struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *Error) Error() string {
	return fmt.Sprintf("jsonrpc error %d: %s", e.Code, e.Message)
}

// ErrEmptyBatch is returned by Parse for "[]".
var ErrEmptyBatch = errors.New("jsonrpc: empty batch")

// Parse reads a body that holds one message or a batch. It reports whether the body was a batch. It checks only the
// JSON shape: call Kind on each message to find the ones that are not valid.
func Parse(body []byte) (msgs []Message, batch bool, err error) {
	body = bytes.TrimSpace(body)
	if len(body) > 0 && body[0] == '[' {
		if err := json.Unmarshal(body, &msgs); err != nil {
			return nil, true, fmt.Errorf("jsonrpc: parse batch: %w", err)
		}
		if len(msgs) == 0 {
			return nil, true, ErrEmptyBatch
		}
		return msgs, true, nil
	}
	var m Message
	if err := json.Unmarshal(body, &m); err != nil {
		return nil, false, fmt.Errorf("jsonrpc: parse: %w", err)
	}
	return []Message{m}, false, nil
}

// Kind classifies the message, or returns Invalid when it breaks a rule of JSON-RPC 2.0.
func (m *Message) Kind() Kind {
	if m.JSONRPC != Version {
		return Invalid
	}
	hasID := len(m.ID) > 0
	if hasID && !validID(m.ID) {
		return Invalid
	}
	if m.Method != "" {
		if m.Result != nil || m.Error != nil {
			return Invalid
		}
		if hasID {
			return Request
		}
		return Notification
	}
	if !hasID || (m.Result != nil) == (m.Error != nil) {
		return Invalid
	}
	return Response
}

// validID accepts a string or a number. A response to a message that could not be read has a null id; the gateway
// never receives such a response from a client, so null is not valid here. The first byte of a JSON value tells its
// type, so an id of another type is refused before it is read.
func validID(id json.RawMessage) bool {
	if _, ok := plainID(id); ok {
		return true
	}
	return len(id) > 0 && (id[0] == '"' || id[0] == '-' || '0' <= id[0] && id[0] <= '9') && json.Valid(id)
}

// IDKey gives a string that is equal for two ids when the ids are equal. Use it as a map key. A string id and a
// number id never share a key, and two spellings of one string (such as "&" and "\u0026") share one.
func IDKey(id json.RawMessage) string {
	if key, ok := plainID(id); ok {
		return key
	}
	return decodedIDKey(id)
}

// plainID gives the key of the ids that clients send almost always: an integer of at most 15 digits, which a float64
// holds exactly, with no sign but "-", no leading zero and no space, or a string of printable ASCII with no escape. Their key is their text, so they need no decoder.
// For any other id it reports false. Then decode the id: plainID and decodedIDKey give the same key.
func plainID(id []byte) (string, bool) {
	if n := len(id); n >= 2 && id[0] == '"' && id[n-1] == '"' {
		for _, c := range id[1 : n-1] {
			if c < 0x20 || c > 0x7e || c == '"' || c == '\\' {
				return "", false
			}
		}
		return "s:" + string(id[1:n-1]), true
	}
	digits := bytes.TrimPrefix(id, []byte("-"))
	if len(digits) == 0 || len(digits) > 15 || len(digits) > 1 && digits[0] == '0' {
		return "", false
	}
	for _, c := range digits {
		if c < '0' || c > '9' {
			return "", false
		}
	}
	return "n:" + string(id), true
}

// decodedIDKey is IDKey for any id: it decodes the id.
func decodedIDKey(id json.RawMessage) string {
	d := json.NewDecoder(bytes.NewReader(id))
	d.UseNumber()
	var v any
	_ = d.Decode(&v) // On an error v stays nil: the id gets a raw key.
	switch v := v.(type) {
	case string:
		return "s:" + v
	case json.Number:
		return "n:" + v.String()
	}
	return "raw:" + string(id)
}

// NewRequest makes a request with a numeric id.
func NewRequest(id int64, method string, params json.RawMessage) Message {
	return Message{JSONRPC: Version, ID: json.RawMessage(strconv.FormatInt(id, 10)), Method: method, Params: params}
}

// NewNotification makes a notification.
func NewNotification(method string, params json.RawMessage) Message {
	return Message{JSONRPC: Version, Method: method, Params: params}
}

// NewResult makes a response that carries result, encoded as JSON.
func NewResult(id json.RawMessage, result any) (Message, error) {
	b, err := json.Marshal(result)
	if err != nil {
		return Message{}, fmt.Errorf("jsonrpc: encode result: %w", err)
	}
	return Message{JSONRPC: Version, ID: id, Result: b}, nil
}

// NewError makes an error response. A nil id becomes null, as JSON-RPC requires when the request id is not known.
func NewError(id json.RawMessage, code int, message string) Message {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	return Message{JSONRPC: Version, ID: id, Error: &Error{Code: code, Message: message}}
}

// Encode writes the messages as one body: a batch when batch is true, else the one message.
func Encode(msgs []Message, batch bool) ([]byte, error) {
	var v any = msgs
	if !batch {
		if len(msgs) != 1 {
			return nil, fmt.Errorf("jsonrpc: encode: %d messages without a batch", len(msgs))
		}
		v = msgs[0]
	}
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	if err := e.Encode(v); err != nil {
		return nil, fmt.Errorf("jsonrpc: encode: %w", err)
	}
	return bytes.TrimSuffix(b.Bytes(), []byte("\n")), nil
}

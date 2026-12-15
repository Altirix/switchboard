package jsonrpc

import (
	"encoding/json"
	"errors"
	"testing"
)

func TestParse(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		body    string
		n       int
		batch   bool
		wantErr bool
	}{
		{name: "one message", body: `{"jsonrpc":"2.0","id":1,"method":"ping"}`, n: 1},
		{name: "space before", body: " \n\t{\"jsonrpc\":\"2.0\",\"method\":\"x\"}", n: 1},
		{name: "batch", body: `[{"jsonrpc":"2.0","id":1,"method":"a"},{"jsonrpc":"2.0","method":"b"}]`, n: 2, batch: true},
		{name: "batch after space", body: ` [{"jsonrpc":"2.0","id":1,"method":"a"}]`, n: 1, batch: true},
		{name: "empty batch", body: `[]`, batch: true, wantErr: true},
		{name: "bad batch", body: `[1,2]`, batch: true, wantErr: true},
		{name: "not json", body: `{`, wantErr: true},
		{name: "empty body", body: ``, wantErr: true},
		{name: "a number", body: `7`, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			msgs, batch, err := Parse([]byte(tc.body))
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, want error %v", err, tc.wantErr)
			}
			if batch != tc.batch {
				t.Errorf("batch = %v, want %v", batch, tc.batch)
			}
			if len(msgs) != tc.n {
				t.Errorf("got %d messages, want %d", len(msgs), tc.n)
			}
		})
	}
}

func TestParseEmptyBatchError(t *testing.T) {
	t.Parallel()
	if _, _, err := Parse([]byte("[]")); !errors.Is(err, ErrEmptyBatch) {
		t.Fatalf("err = %v, want ErrEmptyBatch", err)
	}
}

func TestKind(t *testing.T) {
	t.Parallel()
	cases := []struct {
		body string
		want Kind
	}{
		{`{"jsonrpc":"2.0","id":1,"method":"ping"}`, Request},
		{`{"jsonrpc":"2.0","id":"a","method":"ping","params":{}}`, Request},
		{`{"jsonrpc":"2.0","id":1.5,"method":"ping"}`, Request},
		{`{"jsonrpc":"2.0","method":"notifications/initialized"}`, Notification},
		{`{"jsonrpc":"2.0","id":1,"result":{}}`, Response},
		{`{"jsonrpc":"2.0","id":1,"result":null}`, Response},
		{`{"jsonrpc":"2.0","id":1,"error":{"code":-1,"message":"x"}}`, Response},
		{`{"jsonrpc":"1.0","id":1,"method":"ping"}`, Invalid},
		{`{"id":1,"method":"ping"}`, Invalid},
		{`{"jsonrpc":"2.0","id":null,"method":"ping"}`, Invalid},
		{`{"jsonrpc":"2.0","id":true,"method":"ping"}`, Invalid},
		{`{"jsonrpc":"2.0","id":{},"method":"ping"}`, Invalid},
		{`{"jsonrpc":"2.0","id":[1],"method":"ping"}`, Invalid},
		{`{"jsonrpc":"2.0","id":1,"method":"ping","result":{}}`, Invalid},
		{`{"jsonrpc":"2.0","id":1,"method":"ping","error":{"code":1,"message":""}}`, Invalid},
		{`{"jsonrpc":"2.0","result":{}}`, Invalid},
		{`{"jsonrpc":"2.0","id":1}`, Invalid},
		{`{"jsonrpc":"2.0","id":1,"result":{},"error":{"code":1,"message":""}}`, Invalid},
		{`{"jsonrpc":"2.0"}`, Invalid},
	}
	for _, tc := range cases {
		t.Run(tc.body, func(t *testing.T) {
			t.Parallel()
			msgs, _, err := Parse([]byte(tc.body))
			if err != nil {
				t.Fatal(err)
			}
			if got := msgs[0].Kind(); got != tc.want {
				t.Errorf("Kind = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestKindOfABadRawID(t *testing.T) {
	t.Parallel()
	m := Message{JSONRPC: Version, ID: json.RawMessage(`{`), Method: "x"}
	if m.Kind() != Invalid {
		t.Fatal("an id that is not JSON must be invalid")
	}
}

func TestKindString(t *testing.T) {
	t.Parallel()
	for k, want := range map[Kind]string{Request: "request", Notification: "notification", Response: "response", Invalid: "invalid", Kind(9): "invalid"} {
		if got := k.String(); got != want {
			t.Errorf("%d: %q, want %q", int(k), got, want)
		}
	}
}

func TestIDKey(t *testing.T) {
	t.Parallel()
	if IDKey(json.RawMessage(` 1 `)) != IDKey(json.RawMessage(`1`)) {
		t.Error("space must not change the key")
	}
	if IDKey(json.RawMessage(`1`)) == IDKey(json.RawMessage(`"1"`)) {
		t.Error("a number and a string must differ")
	}
	if IDKey(json.RawMessage(`"&"`)) != IDKey(json.RawMessage(`"\u0026"`)) {
		t.Error("two spellings of one string must share a key")
	}
	cases := map[string]string{`{`: "raw:{", `true`: "raw:true", `"a"`: "s:a", `12`: "n:12"}
	for id, want := range cases {
		if got := IDKey(json.RawMessage(id)); got != want {
			t.Errorf("IDKey(%s) = %q, want %q", id, got, want)
		}
	}
}

func TestEncodeKeepsHTMLCharacters(t *testing.T) {
	t.Parallel()
	b, err := Encode([]Message{NewNotification("a&b", json.RawMessage(`{"x":"<y>"}`))}, false)
	if err != nil || string(b) != `{"jsonrpc":"2.0","method":"a&b","params":{"x":"<y>"}}` {
		t.Errorf("Encode = %s, %v", b, err)
	}
}

func TestBuilders(t *testing.T) {
	t.Parallel()
	req := NewRequest(7, "tools/list", json.RawMessage(`{}`))
	if req.Kind() != Request || string(req.ID) != "7" {
		t.Errorf("NewRequest = %+v", req)
	}
	n := NewNotification("notifications/initialized", nil)
	if n.Kind() != Notification {
		t.Errorf("NewNotification = %+v", n)
	}
	res, err := NewResult(json.RawMessage(`"a"`), map[string]int{"x": 1})
	if err != nil || res.Kind() != Response || string(res.Result) != `{"x":1}` {
		t.Errorf("NewResult = %+v, %v", res, err)
	}
	if _, err := NewResult(json.RawMessage(`1`), make(chan int)); err == nil {
		t.Error("NewResult of a channel must fail")
	}
	e := NewError(nil, CodeInvalidRequest, "bad")
	if string(e.ID) != "null" || e.Error.Code != CodeInvalidRequest || e.Error.Message != "bad" {
		t.Errorf("NewError = %+v", e)
	}
	e = NewError(json.RawMessage(`3`), CodeInternalError, "x")
	if string(e.ID) != "3" || e.Kind() != Response {
		t.Errorf("NewError with id = %+v", e)
	}
	if got := e.Error.Error(); got != "jsonrpc error -32603: x" {
		t.Errorf("Error() = %q", got)
	}
}

func TestEncode(t *testing.T) {
	t.Parallel()
	one := []Message{NewNotification("a", nil)}
	b, err := Encode(one, false)
	if err != nil || string(b) != `{"jsonrpc":"2.0","method":"a"}` {
		t.Errorf("one: %s, %v", b, err)
	}
	b, err = Encode(one, true)
	if err != nil || string(b) != `[{"jsonrpc":"2.0","method":"a"}]` {
		t.Errorf("batch: %s, %v", b, err)
	}
	if _, err := Encode(append(one, one...), false); err == nil {
		t.Error("two messages without a batch must fail")
	}
	if _, err := Encode(nil, false); err == nil {
		t.Error("no message without a batch must fail")
	}
	bad := []Message{{JSONRPC: Version, ID: json.RawMessage(`{`), Method: "x"}}
	if _, err := Encode(bad, false); err == nil {
		t.Error("an id that is not JSON must fail")
	}
}

func TestNullResultKeepsItsValue(t *testing.T) {
	t.Parallel()
	msgs, _, err := Parse([]byte(`{"jsonrpc":"2.0","id":1,"result":null}`))
	if err != nil {
		t.Fatal(err)
	}
	b, err := Encode(msgs, false)
	if err != nil || string(b) != `{"jsonrpc":"2.0","id":1,"result":null}` {
		t.Errorf("round trip = %s, %v", b, err)
	}
}

// The codes are fixed by the JSON-RPC 2.0 specification.
func TestErrorCodes(t *testing.T) {
	t.Parallel()
	got := []int{CodeParseError, CodeInvalidRequest, CodeMethodNotFound, CodeInvalidParams, CodeInternalError}
	want := []int{-32700, -32600, -32601, -32602, -32603}
	for i := range got {
		if got[i] != want[i] {
			t.Errorf("code %d = %d, want %d", i, got[i], want[i])
		}
	}
}

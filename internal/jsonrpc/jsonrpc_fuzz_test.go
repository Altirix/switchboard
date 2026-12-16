package jsonrpc

import (
	"encoding/json"
	"testing"
)

// FuzzParse checks that Parse never panics, and that a body it reads survives Encode and Parse again.
func FuzzParse(f *testing.F) {
	for _, s := range []string{
		`{"jsonrpc":"2.0","id":1,"method":"ping"}`,
		`[{"jsonrpc":"2.0","id":"a","method":"x","params":{"a":[1,2]}},{"jsonrpc":"2.0","method":"n"}]`,
		`{"jsonrpc":"2.0","id":1,"result":null}`,
		`{"jsonrpc":"2.0","id":1,"error":{"code":-32600,"message":"m","data":{}}}`,
		`[]`, `{`, ``, `null`,
	} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, body []byte) {
		msgs, batch, err := Parse(body)
		if err != nil {
			return
		}
		for i := range msgs {
			_ = msgs[i].Kind()
		}
		out, err := Encode(msgs, batch)
		if err != nil {
			// An id or a raw field that is not JSON cannot come from Parse.
			t.Fatalf("Encode of parsed messages: %v", err)
		}
		again, batch2, err := Parse(out)
		if err != nil || batch2 != batch {
			t.Fatalf("Parse of encoded body: %v, batch %v then %v", err, batch, batch2)
		}
		for i := range msgs {
			if diff := difference(msgs[i], again[i]); diff != "" {
				t.Fatalf("%s: %+v then %+v", diff, msgs[i], again[i])
			}
		}
	})
}

// difference names what changed between a message and the same message after Encode and Parse, or gives "".
func difference(a, b Message) string {
	switch {
	case a.Kind() != b.Kind():
		return "kind changed"
	case a.Method != b.Method || IDKey(a.ID) != IDKey(b.ID):
		return "method or id changed"
	case (a.Error == nil) != (b.Error == nil):
		return "error changed"
	case a.Error != nil && (a.Error.Code != b.Error.Code || a.Error.Message != b.Error.Message):
		return "error changed"
	}
	return ""
}

// FuzzPlainID checks that the fast path of IDKey and validID agrees with a full decode of the id.
func FuzzPlainID(f *testing.F) {
	for _, s := range []string{`1`, `-1`, `0`, `-0`, `007`, `1.0`, `1e3`, `"a"`, `""`, `"a\"b"`, `"&"`, `"é"`, `"a` + "\x01" + `"`, `1 2`, `-`, `"`, `null`} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, id []byte) {
		key, ok := plainID(id)
		if !ok {
			return
		}
		if want := decodedIDKey(id); key != want {
			t.Fatalf("plainID(%q) = %q, a decode gives %q", id, key, want)
		}
		var v any
		if err := json.Unmarshal(id, &v); err != nil {
			t.Fatalf("plainID accepts %q, which is not JSON: %v", id, err)
		}
	})
}

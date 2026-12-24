package conf_test

import (
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/Altirix/switchboard/internal/conf"
)

func TestDurationRoundTrip(t *testing.T) {
	t.Parallel()
	var v struct {
		D conf.Duration `json:"d"`
	}

	err := conf.Decode([]byte(`{"d":"90s"}`), &v)
	b, _ := json.Marshal(v)

	if err != nil || time.Duration(v.D) != 90*time.Second || string(b) != `{"d":"1m30s"}` || v.D.String() != "1m30s" {
		t.Errorf("decode = %v, %v; encode %s", v.D, err, b)
	}
}

func TestDecodeRefuses(t *testing.T) {
	t.Parallel()
	for name, body := range map[string]string{
		"unknown key": `{"e":"1s"}`, "not a string": `{"d":1}`, "not a duration": `{"d":"soon"}`,
		"a second value": `{"d":"1s"} {}`, "text after": `{"d":"1s"} x`, "a stray bracket": `{"d":"1s"}]`, "nothing": ``,
	} {
		var v struct {
			D conf.Duration `json:"d"`
		}
		if err := conf.Decode([]byte(body), &v); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestDecodeFromKeepsTheErrorOfAReadAfterTheValue(t *testing.T) {
	t.Parallel()
	errRead := errors.New("the body is too large")
	var v struct{}

	err := conf.DecodeFrom(io.MultiReader(strings.NewReader(`{}`), iotest.ErrReader(errRead)), &v)

	if !errors.Is(err, errRead) {
		t.Errorf("err = %v, want the read's own", err)
	}
}

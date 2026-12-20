package conf_test

import (
	"encoding/json"
	"testing"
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
	} {
		var v struct {
			D conf.Duration `json:"d"`
		}
		if err := conf.Decode([]byte(body), &v); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

package gateway

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/Altirix/switchboard/internal/jsonrpc"
)

func TestNotices(t *testing.T) {
	t.Parallel()
	s := &Session{}
	for i := range maxNotices + 2 {
		s.Notify(fmt.Sprintf("n%d", i))
	}
	failed := jsonrpc.NewError(json.RawMessage("1"), 1, "no")
	if got := s.withNotices(failed); got.Error == nil || len(s.notices) != maxNotices {
		t.Errorf("an error keeps the notices: %+v, %d", got, len(s.notices))
	}
	bare := jsonrpc.Message{ID: json.RawMessage("1"), Result: json.RawMessage(`{"tools":[]}`)}
	if got := s.withNotices(bare); string(got.Result) != `{"tools":[]}` || len(s.notices) != maxNotices {
		t.Errorf("a result without content keeps the notices: %s, %d", got.Result, len(s.notices))
	}
	ok := toolResult(json.RawMessage("1"), "done", nil)
	var r struct {
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(s.withNotices(ok).Result, &r); err != nil {
		t.Fatal(err)
	}
	if len(r.Content) != maxNotices+1 || r.Content[0].Text != "done" || r.Content[1].Text != noticePrefix+"n2" ||
		!strings.HasSuffix(r.Content[maxNotices].Text, fmt.Sprintf("n%d", maxNotices+1)) {
		t.Errorf("content = %+v", r.Content)
	}
	if got := s.withNotices(ok); string(got.Result) != string(ok.Result) {
		t.Errorf("no notices, no change: %s", got.Result)
	}
}

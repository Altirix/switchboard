package kit_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Altirix/switchboard/internal/cap/kit"
)

func TestArgsRefusesAnUnknownKey(t *testing.T) {
	t.Parallel()

	_, err := kit.Args[struct {
		Unit string `json:"unit"`
	}](json.RawMessage(`{"unit":"a","units":"b"}`))

	if err == nil || !strings.Contains(err.Error(), "unknown field") {
		t.Errorf("args = %v", err)
	}
}

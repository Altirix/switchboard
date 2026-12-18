// Package kit holds what the capabilities share.
package kit

import (
	"bytes"
	"encoding/json"
	"fmt"
)

// Args reads a tool's arguments. The agent is not trusted: a key that T does not have is refused, so a typo is not
// read as a missing value.
func Args[T any](raw json.RawMessage) (T, error) {
	var v T
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(&v); err != nil {
		return v, fmt.Errorf("arguments: %w", err)
	}
	return v, nil
}

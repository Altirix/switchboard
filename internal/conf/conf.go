// Package conf reads the JSON that Switchboard takes from outside: its config files and the bodies of its APIs. One
// strict decoder serves them all.
package conf

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"time"
)

// Duration is a time.Duration that reads and writes as a Go duration string, such as "30m".
type Duration time.Duration

// UnmarshalJSON reads a duration string.
func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return fmt.Errorf("duration: %w", err)
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return fmt.Errorf("duration: %w", err)
	}
	*d = Duration(v)
	return nil
}

// MarshalJSON writes a duration string.
func (d Duration) MarshalJSON() ([]byte, error) {
	return json.Marshal(time.Duration(d).String())
}

// String writes the duration as Go does, such as "30m0s".
func (d Duration) String() string { return time.Duration(d).String() }

// errTrailing refuses more JSON after the value.
var errTrailing = errors.New("there is more after the JSON value")

// ReadFile reads the config file of a role.
func ReadFile(path string) ([]byte, error) {
	b, err := os.ReadFile(path) //nolint:gosec // G304: the path comes from the command line of the service.
	if err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	return b, nil
}

// Decode reads b, one JSON value, into v. See DecodeFrom.
func Decode(b []byte, v any) error { return DecodeFrom(bytes.NewReader(b), v) }

// DecodeFrom reads r to its end, one JSON value, into v. A key that v does not have is an error, so that a typo in a
// config is not lost, and a request cannot ask for what this version does not know. Text after the value is an error
// too. The caller bounds r.
func DecodeFrom(r io.Reader, v any) error {
	d := json.NewDecoder(r)
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return err
	}
	if _, err := d.Token(); !errors.Is(err, io.EOF) {
		return errors.Join(errTrailing, err)
	}
	return nil
}

// Package nolint counts the lint suppressions of the Go files (docs/developer-guide.md, section 14). The count may
// only go down: Check fails above the maximum, and below it, until the maximum comes down to the count.
package nolint

import (
	"bytes"
	"errors"
	"fmt"
	"os"
)

// Marker starts a lint suppression. It is written in two parts, so that this file does not count itself.
const Marker = "//" + "nolint"

// Config holds the ratchet. ci/nolint.json holds the value.
type Config struct {
	Max int `json:"max"`
}

var (
	// ErrTooMany is a count above the maximum: a change added a suppression.
	ErrTooMany = errors.New("more lint suppressions than the maximum")
	// ErrTooFew is a count below the maximum: a change removed a suppression, and the maximum must come down.
	ErrTooFew = errors.New("fewer lint suppressions than the maximum")
)

// Count gives the number of markers in files, which are paths below root.
func Count(root string, files []string) (int, error) {
	r, err := os.OpenRoot(root)
	if err != nil {
		return 0, err
	}
	defer func() { _ = r.Close() }()
	n := 0
	for _, name := range files {
		b, err := r.ReadFile(name)
		if err != nil {
			return 0, err
		}
		n += bytes.Count(b, []byte(Marker))
	}
	return n, nil
}

// Check compares count with the maximum of cfg. The error says what to do.
func Check(count int, cfg Config) error {
	switch {
	case count > cfg.Max:
		return fmt.Errorf("%w: %d, and the maximum is %d. Fix the code, and remove the new suppressions",
			ErrTooMany, count, cfg.Max)
	case count < cfg.Max:
		return fmt.Errorf("%w: %d, and the maximum is %d. Lower max in ci/nolint.json to %d, so that the count only goes down",
			ErrTooFew, count, cfg.Max, count)
	}
	return nil
}

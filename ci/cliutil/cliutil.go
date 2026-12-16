// Package cliutil holds what the CI commands share: their exit and their JSON files.
package cliutil

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
)

// Exit ends a command with the error of its run. A nil error returns. An error that wraps failed exits 1: the
// command already printed why. Any other error is printed, and exits 2.
func Exit(name string, err, failed error) {
	switch {
	case err == nil:
		return
	case errors.Is(err, failed):
		os.Exit(1)
	}
	fmt.Fprintln(os.Stderr, name+":", err)
	os.Exit(2)
}

// ReadJSON decodes the JSON file at path into v.
func ReadJSON(path string, v any) error {
	data, err := os.ReadFile(path) //nolint:gosec // a path the developer gives on the command line
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, v); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

// WriteJSON writes v to path as indented JSON with a final newline.
func WriteJSON(path string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	//nolint:gosec // The files are public reports, and the path is the one the developer gives.
	return os.WriteFile(path, append(data, '\n'), 0o644)
}

// Package calllog holds what the gateway and the edge share about their call logs: one log line for each tools/call
// (docs/gateway.md, section 12.4, and docs/edge.md, section 6).
package calllog

import "fmt"

// Mode is what the log holds of each call: the setting callLog.
type Mode string

const (
	// Full logs each call with its arguments. It is the default.
	Full Mode = "full"
	// NoArguments logs each call without its arguments.
	NoArguments Mode = "no-arguments"
	// Off logs no call.
	Off Mode = "off"
)

// Complete sets the default and refuses an unknown mode.
func (m *Mode) Complete() error {
	switch *m {
	case "":
		*m = Full
	case Full, NoArguments, Off:
	default:
		return fmt.Errorf("callLog %q: use %s, %s or %s", *m, Full, NoArguments, Off)
	}
	return nil
}

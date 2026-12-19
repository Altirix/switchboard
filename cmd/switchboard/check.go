package main

import (
	"errors"
	"fmt"
	"io"
	"strings"
)

// The checks that each role makes at start, on the host, and that -check leaves out. The check mode runs where the
// host is not ready, such as in the Nix build sandbox: no network, no state folder, no secret files.
const (
	gatewayHostChecks = "the state folder, the secret and token files, each view.web folder, the listen addresses, " +
		"the runner socket, and the probe of each kind's server"
	relayHostChecks  = "the secret file, the state folder, git, ssh, and the gateway's address"
	runnerHostChecks = "the socket, the socket group, the socket user, and the user of each kind"
	// remoteRunnerHostChecks are the checks of a remote runner at start, and when it connects to the gateway.
	remoteRunnerHostChecks = "the token file, the CA file, the state folder, the gateway's address and certificate, " +
		"and the kinds that the gateway gives the runner"
)

// reportCheck writes the result of a config check, and gives the exit code: 0 for a valid config, 1 for a config
// with problems. It writes each problem on its own line.
func reportCheck(role, path, hostChecks string, err error, stdout, stderr io.Writer) int {
	if err == nil {
		_, _ = fmt.Fprintf(stdout, "%s config %s is valid.\nNot checked now, but at start: %s.\n", role, path, hostChecks)
		return 0
	}
	problems := []error{err}
	var joined interface{ Unwrap() []error }
	if errors.As(err, &joined) {
		problems = joined.Unwrap()
	}
	_, _ = fmt.Fprintf(stderr, "%s config %s is not valid:\n", role, path)
	for _, p := range problems {
		_, _ = fmt.Fprintln(stderr, strings.ReplaceAll(p.Error(), "\n", " "))
	}
	return 1
}

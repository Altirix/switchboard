// Package logtext makes text from a request safe to log: no line break in it can start a forged log line.
package logtext

import "strings"

// Clean writes each carriage return and line feed of s as the two characters \r or \n.
func Clean(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "\r", `\r`), "\n", `\n`)
}

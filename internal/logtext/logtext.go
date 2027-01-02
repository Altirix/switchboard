// Package logtext makes text from outside safe to log, keep and show.
package logtext

import (
	"strings"
	"unicode"
)

// Clean keeps a line break of s from starting a forged log line. It writes each
// carriage return and line feed as the two characters \r or \n.
func Clean(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "\r", `\r`), "\n", `\n`)
}

// Bound makes a string from an agent or its server safe to keep and show. It cuts s to at most n bytes, drops
// bytes that are not UTF-8, and makes each rune that is not printable a space. Bidi and zero-width runes are not
// printable.
func Bound(s string, n int) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return ' '
	}, strings.ToValidUTF8(s[:min(len(s), n)], ""))
}

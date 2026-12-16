package jsonrpc

import (
	"strings"
	"testing"
)

const benchCall = `{"jsonrpc":"2.0","id":17,"method":"tools/call","params":{"name":"edit","arguments":{"path":"boards/main/main.kicad_sch","text":"` +
	`(kicad_sch (version 20231120) (generator eeschema) (uuid 0b5c3e64-1b0e-4f4e-9a55-8c5c8a2d6b1f))"}}}`

func benchParse(b *testing.B, body []byte, want int) {
	b.Helper()
	b.SetBytes(int64(len(body)))
	b.ReportAllocs()
	for b.Loop() {
		msgs, _, err := Parse(body)
		if err != nil || len(msgs) != want {
			b.Fatalf("Parse = %d messages, %v", len(msgs), err)
		}
	}
}

func BenchmarkParse(b *testing.B) { benchParse(b, []byte(benchCall), 1) }

func BenchmarkParseBatch(b *testing.B) {
	benchParse(b, []byte("["+strings.TrimSuffix(strings.Repeat(benchCall+",", 32), ",")+"]"), 32)
}

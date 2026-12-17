package sshkey

import (
	"bytes"
	"crypto/ed25519"
	"encoding/binary"
	"encoding/pem"
	"strings"
	"testing"
)

func TestGenerate(t *testing.T) {
	t.Parallel()
	priv, pub, err := Generate("switchboard-board")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(pub, "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAI") || !strings.HasSuffix(pub, " switchboard-board") {
		t.Fatalf("public = %q", pub)
	}
	block, rest := pem.Decode(priv)
	if block == nil || block.Type != "OPENSSH PRIVATE KEY" || len(rest) != 0 {
		t.Fatalf("private = %q", priv)
	}
	b := block.Bytes
	if !bytes.HasPrefix(b, []byte("openssh-key-v1\x00")) {
		t.Fatal("no magic")
	}
	// The private section is the last string. Its key signs, and its public half is the public line's key.
	key, err := ParsePublic(pub)
	if err != nil {
		t.Fatal(err)
	}
	inner := lastString(t, b)
	if len(inner)%8 != 0 || !bytes.Equal(inner[0:4], inner[4:8]) {
		t.Fatalf("private section: %d bytes, check %x %x", len(inner), inner[0:4], inner[4:8])
	}
	i := bytes.Index(inner, key)
	if i < 0 {
		t.Fatal("the private section has no public key")
	}
	full := ed25519.PrivateKey(inner[i+len(key)+4 : i+len(key)+4+ed25519.PrivateKeySize])
	if sig := ed25519.Sign(full, []byte("x")); !ed25519.Verify(key, []byte("x"), sig) {
		t.Fatal("the private key does not match the public key")
	}
	fp, err := Fingerprint(pub)
	if err != nil || !strings.HasPrefix(fp, "SHA256:") || len(fp) != 7+43 {
		t.Fatalf("fingerprint = %q, %v", fp, err)
	}
	if _, other, _ := Generate(""); other == pub || strings.Count(other, " ") != 1 {
		t.Fatalf("a second key = %q", other)
	}
}

func lastString(t *testing.T, b []byte) []byte {
	t.Helper()
	b = b[len("openssh-key-v1\x00"):]
	var last []byte
	for i := 0; len(b) >= 4; i++ {
		if i == 3 {
			b = b[4:] // The count of keys.
			continue
		}
		n := binary.BigEndian.Uint32(b)
		last, b = b[4:4+n], b[4+n:]
	}
	return last
}

func TestParsePublicRefuses(t *testing.T) {
	t.Parallel()
	_, good, err := Generate("c")
	if err != nil {
		t.Fatal(err)
	}
	f := strings.Fields(good)
	for _, bad := range []string{"", "ssh-rsa " + f[1], "ssh-ed25519", "ssh-ed25519 !!!", "ssh-ed25519 " + f[1][:20], "ssh-ed25519 AAAAB3NzaC1yc2EAAAADAQABAAAAgQ" + f[1][42:]} {
		if _, err := Fingerprint(bad); err == nil {
			t.Errorf("%q: no error", bad)
		}
	}
}

func TestAPublicKeyLineWithNoCommentIsAKey(t *testing.T) {
	t.Parallel()
	// Arrange
	_, line, err := Generate("c")
	if err != nil {
		t.Fatal(err)
	}
	bare := strings.Join(strings.Fields(line)[:2], " ")

	// Act
	got, err := Fingerprint(bare)

	// Assert: the comment is no part of the key.
	if want, _ := Fingerprint(line); err != nil || got != want {
		t.Errorf("fingerprint = %q, %v, want %q", got, err, want)
	}
}

// readStrings reads n length-prefixed strings of b, and gives them and what follows the last whole one.
func readStrings(b []byte, n int) ([][]byte, []byte) {
	var out [][]byte
	for range n {
		size := binary.BigEndian.Uint32(b)
		out, b = append(out, b[4:4+size]), b[4+size:]
	}
	return out, b
}

func TestThePrivateSectionIsPaddedAsOpenSSHChecks(t *testing.T) {
	t.Parallel()
	// OpenSSH refuses a private key that is not whole 8-byte blocks, or whose padding is not 1, 2, 3 and so on. Comments of each length mod 8 give each
	// length of padding.
	for n := range 8 {
		// Arrange
		comment := strings.Repeat("c", n)

		// Act
		priv, _, err := Generate(comment)
		if err != nil {
			t.Fatal(err)
		}

		// Assert: after the check words, the key type, the public key, the private key and the comment.
		block, _ := pem.Decode(priv)
		inner := lastString(t, block.Bytes)
		fields, pad := readStrings(inner[8:], 4)
		if string(fields[3]) != comment || len(inner)%8 != 0 {
			t.Fatalf("comment %d: read %q, %d bytes in all", n, fields[3], len(inner))
		}
		for i, b := range pad {
			if int(b) != i+1 {
				t.Errorf("comment %d: padding %v", n, pad)
				break
			}
		}
	}
}

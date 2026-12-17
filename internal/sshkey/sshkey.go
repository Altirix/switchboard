// Package sshkey makes the relay's deploy keys: ed25519 keys in the OpenSSH formats, with the standard library only.
// The private key is the unencrypted "openssh-key-v1" form that ssh -i reads. The public key is the one line that
// GitHub's deploy key page takes.
package sshkey

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"strings"
)

// keyType is the OpenSSH name of ed25519 keys.
const keyType = "ssh-ed25519"

// Generate makes a key. It gives the private key in PEM, and the public key line, which ends with comment.
func Generate(comment string) (private []byte, public string, err error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, "", err
	}
	return encodePrivate(pub, priv, comment), Public(pub, comment), nil
}

// Public gives the public key line of pub.
func Public(pub ed25519.PublicKey, comment string) string {
	line := keyType + " " + base64.StdEncoding.EncodeToString(blob(pub))
	if comment != "" {
		line += " " + comment
	}
	return line
}

// blob is the wire form of a public key.
func blob(pub ed25519.PublicKey) []byte {
	var b bytes.Buffer
	putString(&b, []byte(keyType))
	putString(&b, pub)
	return b.Bytes()
}

func putString(b *bytes.Buffer, s []byte) {
	_ = binary.Write(b, binary.BigEndian, uint32(len(s))) //nolint:gosec // G115: a key part is far below 4 GiB.
	b.Write(s)
}

// encodePrivate writes the openssh-key-v1 form, with no cipher and no passphrase.
func encodePrivate(pub ed25519.PublicKey, priv ed25519.PrivateKey, comment string) []byte {
	var check [4]byte
	_, _ = rand.Read(check[:])
	var inner bytes.Buffer
	inner.Write(check[:])
	inner.Write(check[:])
	putString(&inner, []byte(keyType))
	putString(&inner, pub)
	putString(&inner, priv)
	putString(&inner, []byte(comment))
	// The padding is 1, 2, 3 and so on, to a whole number of 8-byte blocks.
	for i := range (8 - inner.Len()%8) % 8 {
		inner.WriteByte(byte(i + 1))
	}
	var out bytes.Buffer
	out.WriteString("openssh-key-v1\x00")
	putString(&out, []byte("none"))
	putString(&out, []byte("none"))
	putString(&out, nil)
	_ = binary.Write(&out, binary.BigEndian, uint32(1))
	putString(&out, blob(pub))
	putString(&out, inner.Bytes())
	return pem.EncodeToMemory(&pem.Block{Type: "OPENSSH PRIVATE KEY", Bytes: out.Bytes()})
}

// ErrNotAKey says that a public key line is not an ed25519 key.
var ErrNotAKey = errors.New("not an ssh-ed25519 public key")

// ParsePublic reads a public key line, as Public writes it, and gives the key.
func ParsePublic(line string) (ed25519.PublicKey, error) {
	f := strings.Fields(line)
	if len(f) < 2 || f[0] != keyType {
		return nil, ErrNotAKey
	}
	b, err := base64.StdEncoding.DecodeString(f[1])
	if err != nil || len(b) != 4+len(keyType)+4+ed25519.PublicKeySize {
		return nil, ErrNotAKey
	}
	pub := ed25519.PublicKey(b[4+len(keyType)+4:])
	if !bytes.Equal(blob(pub), b) {
		return nil, ErrNotAKey
	}
	return pub, nil
}

// Fingerprint gives the SHA256 fingerprint of a public key line, as ssh-keygen -l and GitHub show it.
func Fingerprint(line string) (string, error) {
	pub, err := ParsePublic(line)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(blob(pub))
	return "SHA256:" + base64.RawStdEncoding.EncodeToString(sum[:]), nil
}

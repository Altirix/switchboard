package remote

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"log/slog"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// gatewayCert is a self-signed certificate for 127.0.0.1, which is its own CA.
func gatewayCert(t *testing.T) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	must(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "gateway"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}, IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	must(t, err)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// tlsRig starts a runner with the TLS options that edit sets, against a gateway with cert that lets in any runner.
// in is closed when the runner is in.
func tlsRig(t *testing.T, cert tls.Certificate, edit func(*Config)) (in <-chan struct{}, logs *syncBuffer) {
	t.Helper()
	var lc net.ListenConfig
	inner, err := lc.Listen(ctx(t), "tcp", "127.0.0.1:0")
	must(t, err)
	ln := tls.NewListener(inner, &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13})
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				if client, _, err := Accept(ctx(t), c, func(Hello) error { return nil }); err == nil {
					<-t.Context().Done()
					_ = client.Close()
				}
			}()
		}
	}()
	cfg := baseConfig(t, inner.Addr().String())
	cfg.Gateway, cfg.Insecure = "https://"+inner.Addr().String(), false
	edit(&cfg)
	must(t, errors.Join(cfg.completeAll()...))
	logs = &syncBuffer{}
	a, err := New(cfg, "test", slog.New(slog.NewTextHandler(logs, nil)))
	must(t, err)
	a.Retry = time.Hour
	up := make(chan struct{})
	var once sync.Once
	a.Connected = func(bool) { once.Do(func() { close(up) }) }
	go func() { _ = a.Run(t.Context()) }()
	return up, logs
}

// connected reports whether in is closed within the test's wait.
func connected(in <-chan struct{}) bool {
	select {
	case <-in:
		return true
	case <-time.After(wait):
		return false
	}
}

func pin(cert tls.Certificate) string {
	sum := sha256.Sum256(cert.Certificate[0])
	return hex.EncodeToString(sum[:])
}

func TestRunnerConnectsToTheGatewayWithThePinnedCertificate(t *testing.T) {
	t.Parallel()
	cert := gatewayCert(t)

	in, _ := tlsRig(t, cert, func(c *Config) { c.CertSHA256 = pin(cert) })

	if !connected(in) {
		t.Fatal("the runner did not connect")
	}
}

func TestRunnerRefusesAGatewayWhoseCertificateIsNotThePin(t *testing.T) {
	t.Parallel()
	cert := gatewayCert(t)
	other := gatewayCert(t)

	_, logs := tlsRig(t, cert, func(c *Config) { c.CertSHA256 = pin(other) })

	waitFor(t, "the runner to log the refusal", func() bool { return strings.Contains(logs.String(), "does not match certSha256") })
}

func TestRunnerConnectsToAGatewayThatItsCAFileSigns(t *testing.T) {
	t.Parallel()
	cert := gatewayCert(t)
	ca := filepath.Join(t.TempDir(), "ca.pem")
	must(t, os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]}), 0o600))

	in, _ := tlsRig(t, cert, func(c *Config) { c.CAFile = ca })

	if !connected(in) {
		t.Fatal("the runner did not connect")
	}
}

func TestRunnerRefusesAGatewayThatItsCAFileDoesNotSign(t *testing.T) {
	t.Parallel()
	cert := gatewayCert(t)
	ca := filepath.Join(t.TempDir(), "ca.pem")
	must(t, os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: gatewayCert(t).Certificate[0]}), 0o600))

	_, logs := tlsRig(t, cert, func(c *Config) { c.CAFile = ca })

	waitFor(t, "the runner to log the refusal", func() bool { return strings.Contains(logs.String(), "certificate") })
}

func TestCAFileWithoutACertificateIsAnError(t *testing.T) {
	t.Parallel()
	cfg := baseConfig(t, "127.0.0.1:1")
	cfg.Gateway, cfg.Insecure = "https://127.0.0.1:1", false
	cfg.CAFile = filepath.Join(t.TempDir(), "ca.pem")
	must(t, os.WriteFile(cfg.CAFile, []byte("not a certificate"), 0o600))
	must(t, errors.Join(cfg.completeAll()...))

	_, err := New(cfg, "test", nil)

	if err == nil || !strings.Contains(err.Error(), "no PEM certificate") {
		t.Fatalf("err = %v", err)
	}
}

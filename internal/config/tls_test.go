package config

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func writeSelfSigned(t *testing.T, dir string) (certPath, keyPath string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "localhost"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{"localhost"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	certPath = filepath.Join(dir, "cert.pem")
	keyPath = filepath.Join(dir, "key.pem")
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	return certPath, keyPath
}

// Both files are required: a half-configured listener would serve plain HTTP.
func TestParseRequiresBothTLSFiles(t *testing.T) {
	if _, err := Parse([]byte("tls_cert_file: cert.pem\n"), "test"); err == nil {
		t.Fatal("a certificate without its key must not parse")
	}
	if _, err := Parse([]byte("tls_key_file: key.pem\n"), "test"); err == nil {
		t.Fatal("a key without its certificate must not parse")
	}
}

func TestTLSConfigLoadsPair(t *testing.T) {
	dir := t.TempDir()
	certPath, keyPath := writeSelfSigned(t, dir)
	cfg, err := Parse([]byte("tls_cert_file: "+certPath+"\ntls_key_file: "+keyPath+"\n"), filepath.Join(dir, "config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	tlsConfig, err := cfg.TLSConfig()
	if err != nil {
		t.Fatal(err)
	}
	if tlsConfig == nil || len(tlsConfig.Certificates) != 1 {
		t.Fatalf("TLSConfig = %+v", tlsConfig)
	}
	if tlsConfig.MinVersion != tls.VersionTLS12 {
		t.Fatalf("MinVersion = %x, want TLS 1.2", tlsConfig.MinVersion)
	}
	if plain, err := Default().TLSConfig(); plain != nil || err != nil {
		t.Fatalf("without the files TLSConfig = %+v, %v; want nil, nil", plain, err)
	}
	cfg.TLSKeyFile = filepath.Join(dir, "missing.pem")
	if _, err := cfg.TLSConfig(); err == nil {
		t.Fatal("an unreadable key must fail")
	}
}

// Relative TLS paths follow the config file, like data_dir does.
func TestTLSConfigResolvesRelativePaths(t *testing.T) {
	dir := t.TempDir()
	writeSelfSigned(t, dir)
	cfg, err := Parse([]byte("tls_cert_file: cert.pem\ntls_key_file: key.pem\n"), filepath.Join(dir, "config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.TLSCertFile != filepath.Join(dir, "cert.pem") || cfg.TLSKeyFile != filepath.Join(dir, "key.pem") {
		t.Fatalf("paths = %q, %q", cfg.TLSCertFile, cfg.TLSKeyFile)
	}
}

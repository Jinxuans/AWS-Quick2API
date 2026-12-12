package server

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"quick2api/internal/config"
)

// selfSignedFiles writes a certificate for 127.0.0.1/localhost into dir and
// returns the two paths and the certificate pool a client needs to trust it.
func selfSignedFiles(t *testing.T) (certPath, keyPath string, roots *x509.CertPool) {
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
	dir := t.TempDir()
	certPath = filepath.Join(dir, "cert.pem")
	keyPath = filepath.Join(dir, "key.pem")
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	parsed, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	roots = x509.NewCertPool()
	roots.AddCert(parsed)
	return certPath, keyPath, roots
}

// Serving over TLS makes the admin session cookie Secure: isHTTPSRequest sees
// r.TLS instead of needing the X-Forwarded-Proto header.
func TestAdminLoginOverTLSGetsSecureCookie(t *testing.T) {
	srv := newTestServer(t)
	srv.conf().AdminPassword = "TestStrongPass!99"
	srv.adminAuth = newAdminAuthManager(config.AdminUsername, srv.conf().AdminPassword)
	certPath, keyPath, roots := selfSignedFiles(t)
	srv.conf().TLSCertFile, srv.conf().TLSKeyFile = certPath, keyPath
	tlsConfig, err := srv.conf().TLSConfig()
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewUnstartedServer(srv)
	ts.TLS = tlsConfig
	ts.StartTLS()
	defer ts.Close()
	ts.Client().Transport.(*http.Transport).TLSClientConfig = &tls.Config{RootCAs: roots}

	body, _ := json.Marshal(map[string]string{"username": "root", "password": "TestStrongPass!99"})
	response, err := ts.Client().Post(ts.URL+"/admin/auth/login", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("login over TLS: %d", response.StatusCode)
	}
	cookies := response.Cookies()
	if len(cookies) != 1 || !cookies[0].Secure || !cookies[0].HttpOnly {
		t.Fatalf("the session cookie must be Secure over TLS: %+v", cookies)
	}
}

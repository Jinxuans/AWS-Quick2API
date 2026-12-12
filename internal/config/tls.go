package config

import (
	"crypto/tls"
	"errors"
	"fmt"
)

// TLSConfig returns the server's TLS configuration when tls_cert_file and
// tls_key_file are set, nil for plain HTTP. TLS 1.2 is the minimum. The
// certificate is loaded here so a bad or unreadable pair fails at start, not
// on the first request.
func (c Config) TLSConfig() (*tls.Config, error) {
	if c.TLSCertFile == "" && c.TLSKeyFile == "" {
		return nil, nil
	}
	if c.TLSCertFile == "" || c.TLSKeyFile == "" {
		return nil, errors.New("tls_cert_file and tls_key_file must both be set")
	}
	cert, err := tls.LoadX509KeyPair(c.TLSCertFile, c.TLSKeyFile)
	if err != nil {
		return nil, fmt.Errorf("load TLS certificate %s: %w", c.TLSCertFile, err)
	}
	return &tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS12,
	}, nil
}

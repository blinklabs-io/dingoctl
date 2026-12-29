// Copyright 2026 Blink Labs Software
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package client

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"
)

// buildTransport returns an http.RoundTripper appropriate for cfg.
//
//   - TLS=false → plain-text HTTP/2 (h2c) so ConnectRPC streams work without
//     certificates.
//   - TLS=true, Insecure=false → standard TLS; Go auto-negotiates HTTP/2 via
//     ALPN.  Optional custom CA and client keypair for mTLS.
//   - TLS=true, Insecure=true → same as above but cert verification is
//     skipped; intended only for local development.
func buildTransport(cfg Config) (http.RoundTripper, error) {
	if !cfg.TLS && !cfg.Insecure {
		// Plain-text HTTP/2 (h2c) uses a direct TCP dial without a TLS handshake.
		protocols := new(http.Protocols)
		protocols.SetUnencryptedHTTP2(true)
		return &http.Transport{
			Protocols: protocols,
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, addr)
			},
		}, nil
	}

	tlsCfg := &tls.Config{
		InsecureSkipVerify: cfg.Insecure, // #nosec G402 -- off unless the user opts in with --insecure
		MinVersion:         tls.VersionTLS12,
		ServerName:         cfg.ServerName, // empty: the transport uses the dialed host
	}

	if cfg.CACert != "" {
		pool := x509.NewCertPool()
		pem, err := os.ReadFile(cfg.CACert)
		if err != nil {
			return nil, fmt.Errorf("reading CA cert %q: %w", cfg.CACert, err)
		}
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("no valid PEM certificates found in %q", cfg.CACert)
		}
		tlsCfg.RootCAs = pool
	}

	if cfg.ClientCert != "" || cfg.ClientKey != "" {
		cert, err := tls.LoadX509KeyPair(cfg.ClientCert, cfg.ClientKey)
		if err != nil {
			return nil, fmt.Errorf("loading mTLS keypair (%q, %q): %w", cfg.ClientCert, cfg.ClientKey, err)
		}
		if err := checkClientCertValidity(cfg, cert); err != nil {
			return nil, err
		}
		tlsCfg.Certificates = []tls.Certificate{cert}
	}

	// ForceAttemptHTTP2 ensures the transport proactively tries HTTP/2 even
	// on non-default TLS configs (Go disables it otherwise).
	return &http.Transport{
		TLSClientConfig:   tlsCfg,
		ForceAttemptHTTP2: true,
	}, nil
}

// ClientCertExpiryWarning is how close to its NotAfter a client certificate
// must be before it is reported as expiring soon.
const ClientCertExpiryWarning = 7 * 24 * time.Hour

// CertificateInfo describes a certificate's identity and validity window
// relative to the time it was inspected at.
type CertificateInfo struct {
	SubjectCN    string
	Issuer       string
	NotBefore    time.Time
	NotAfter     time.Time
	Remaining    time.Duration
	Expired      bool
	NotYetValid  bool
	ExpiringSoon bool
}

// InspectCertificate reports leaf's identity and validity window at now.
// ExpiringSoon is set only for a certificate that is currently valid.
func InspectCertificate(leaf *x509.Certificate, now time.Time) CertificateInfo {
	info := CertificateInfo{
		SubjectCN:   leaf.Subject.CommonName,
		Issuer:      leaf.Issuer.String(),
		NotBefore:   leaf.NotBefore,
		NotAfter:    leaf.NotAfter,
		Remaining:   leaf.NotAfter.Sub(now),
		Expired:     now.After(leaf.NotAfter),
		NotYetValid: now.Before(leaf.NotBefore),
	}
	info.ExpiringSoon = !info.Expired && !info.NotYetValid &&
		info.Remaining <= ClientCertExpiryWarning
	return info
}

// InspectCertificateFile parses the first CERTIFICATE block in the PEM file
// at path, which for a TLS chain file is the leaf, and reports it as
// InspectCertificate does.
func InspectCertificateFile(path string, now time.Time) (CertificateInfo, error) {
	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return CertificateInfo{}, fmt.Errorf("reading certificate %q: %w", path, err)
	}
	for {
		var block *pem.Block
		block, data = pem.Decode(data)
		if block == nil {
			return CertificateInfo{}, fmt.Errorf("no PEM certificate found in %q", path)
		}
		if block.Type != "CERTIFICATE" {
			continue
		}
		leaf, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return CertificateInfo{}, fmt.Errorf("parsing certificate %q: %w", path, err)
		}
		return InspectCertificate(leaf, now), nil
	}
}

// ParseCertificateChain parses every certificate in pair and returns the leaf.
// Loading a keypair parses only the leaf, so without this a corrupt
// intermediate is first noticed by the server, which fails the handshake.
func ParseCertificateChain(pair tls.Certificate) (*x509.Certificate, error) {
	var leaf *x509.Certificate
	for i, der := range pair.Certificate {
		cert, err := x509.ParseCertificate(der)
		if err != nil {
			return nil, fmt.Errorf("parsing certificate %d of the chain: %w", i+1, err)
		}
		if i == 0 {
			leaf = cert
		}
	}
	if leaf == nil {
		return nil, errors.New("the chain contains no certificate")
	}
	return leaf, nil
}

// checkClientCertValidity rejects an unparsable chain, or a client certificate
// outside its validity window, before any dial: the server would reject it
// during the handshake with an opaque TLS alert that does not name the local
// file at fault.
func checkClientCertValidity(cfg Config, cert tls.Certificate) error {
	leaf, err := ParseCertificateChain(cert)
	if err != nil {
		return fmt.Errorf("mTLS client certificate %q: %w", cfg.ClientCert, err)
	}
	now := time.Now()
	if cfg.Now != nil {
		now = cfg.Now()
	}
	info := InspectCertificate(leaf, now)
	switch {
	case info.Expired:
		return fmt.Errorf(
			"mTLS client certificate %q expired at %s; re-import or renew the certificate",
			cfg.ClientCert, leaf.NotAfter.UTC().Format(time.RFC3339),
		)
	case info.NotYetValid:
		return fmt.Errorf(
			"mTLS client certificate %q is not valid until %s; check the system clock or the certificate",
			cfg.ClientCert, leaf.NotBefore.UTC().Format(time.RFC3339),
		)
	case info.ExpiringSoon && cfg.WarnWriter != nil:
		_, _ = fmt.Fprintf(
			cfg.WarnWriter,
			"warning: mTLS client certificate %q expires in %s (%s)\n",
			cfg.ClientCert,
			info.Remaining.Round(time.Second),
			leaf.NotAfter.UTC().Format(time.RFC3339),
		)
	}
	return nil
}

// serverBaseURL constructs the scheme+authority URL for cfg.
func serverBaseURL(cfg Config) string {
	scheme := "http"
	if cfg.TLS || cfg.Insecure {
		scheme = "https"
	}
	return scheme + "://" + cfg.Address
}

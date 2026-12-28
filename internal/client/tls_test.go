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
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"io"
	"log"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

var testNow = time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

// writeClientKeypair writes a CA-signed client certificate valid from
// notBefore to notAfter, and its key, into a temporary directory.
func writeClientKeypair(t *testing.T, notBefore, notAfter time.Time) (certPath, keyPath string) {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test-clients-ca"},
		NotBefore:             testNow.Add(-24 * time.Hour),
		NotAfter:              testNow.Add(365 * 24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "operator"},
		NotBefore:    notBefore,
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(leafKey)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	certPath = filepath.Join(dir, "tls.crt")
	keyPath = filepath.Join(dir, "tls.key")
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	if err := os.WriteFile(certPath, certPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, keyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	return certPath, keyPath
}

func mtlsConfig(certPath, keyPath string, warn *bytes.Buffer) Config {
	cfg := Config{
		Address:    "localhost:1",
		TLS:        true,
		ClientCert: certPath,
		ClientKey:  keyPath,
		Now:        func() time.Time { return testNow },
	}
	if warn != nil {
		cfg.WarnWriter = warn
	}
	return cfg
}

func TestBuildTransport_ExpiredClientCertRejected(t *testing.T) {
	notAfter := testNow.Add(-time.Hour)
	certPath, keyPath := writeClientKeypair(t, testNow.Add(-48*time.Hour), notAfter)

	_, err := buildTransport(mtlsConfig(certPath, keyPath, nil))
	if err == nil {
		t.Fatal("expected an error for an expired client certificate")
	}
	for _, want := range []string{strconv.Quote(certPath), "expired at", notAfter.Format(time.RFC3339)} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not contain %q", err, want)
		}
	}
}

func TestNew_ExpiredClientCertRejected(t *testing.T) {
	certPath, keyPath := writeClientKeypair(t, testNow.Add(-48*time.Hour), testNow.Add(-time.Second))

	if _, err := New(mtlsConfig(certPath, keyPath, nil)); err == nil {
		t.Fatal("New accepted an expired client certificate")
	}
}

func TestBuildTransport_NotYetValidClientCertRejected(t *testing.T) {
	notBefore := testNow.Add(time.Hour)
	certPath, keyPath := writeClientKeypair(t, notBefore, testNow.Add(48*time.Hour))

	_, err := buildTransport(mtlsConfig(certPath, keyPath, nil))
	if err == nil {
		t.Fatal("expected an error for a not-yet-valid client certificate")
	}
	for _, want := range []string{strconv.Quote(certPath), "not valid until", notBefore.Format(time.RFC3339)} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not contain %q", err, want)
		}
	}
}

func TestBuildTransport_ExpiryWarning(t *testing.T) {
	tests := []struct {
		name      string
		remaining time.Duration
		wantWarn  bool
	}{
		{"one hour left", time.Hour, true},
		{"exactly the warning window", ClientCertExpiryWarning, true},
		{"just outside the warning window", ClientCertExpiryWarning + time.Second, false},
		{"far from expiry", 90 * 24 * time.Hour, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			notAfter := testNow.Add(tt.remaining)
			certPath, keyPath := writeClientKeypair(t, testNow.Add(-time.Hour), notAfter)
			var warn bytes.Buffer

			if _, err := buildTransport(mtlsConfig(certPath, keyPath, &warn)); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			got := warn.String()
			if !tt.wantWarn {
				if got != "" {
					t.Fatalf("unexpected warning: %q", got)
				}
				return
			}
			if strings.Count(got, "\n") != 1 || !strings.HasSuffix(got, "\n") {
				t.Errorf("warning is not a single line: %q", got)
			}
			for _, want := range []string{"warning:", strconv.Quote(certPath), notAfter.Format(time.RFC3339)} {
				if !strings.Contains(got, want) {
					t.Errorf("warning %q does not contain %q", got, want)
				}
			}
		})
	}
}

func TestBuildTransport_ExpiringWithoutWarnWriter(t *testing.T) {
	certPath, keyPath := writeClientKeypair(t, testNow.Add(-time.Hour), testNow.Add(time.Hour))

	if _, err := buildTransport(mtlsConfig(certPath, keyPath, nil)); err != nil {
		t.Fatalf("an expiring but valid certificate must still load: %v", err)
	}
}

func TestBuildTransport_CorruptChainCertificateRejected(t *testing.T) {
	certPath, keyPath := writeClientKeypair(t, testNow.Add(-time.Hour), testNow.Add(90*24*time.Hour))
	leaf, err := os.ReadFile(certPath)
	if err != nil {
		t.Fatal(err)
	}
	corrupt := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("garbage")})
	if err := os.WriteFile(certPath, append(leaf, corrupt...), 0o600); err != nil {
		t.Fatal(err)
	}

	_, err = buildTransport(mtlsConfig(certPath, keyPath, nil))
	if err == nil {
		t.Fatal("expected an error for a corrupt chain certificate")
	}
	for _, want := range []string{strconv.Quote(certPath), "certificate 2 of the chain"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not contain %q", err, want)
		}
	}
}

func TestInspectCertificateFile(t *testing.T) {
	notBefore := testNow.Add(-time.Hour)
	notAfter := testNow.Add(3 * 24 * time.Hour)
	certPath, keyPath := writeClientKeypair(t, notBefore, notAfter)

	info, err := InspectCertificateFile(certPath, testNow)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if info.SubjectCN != "operator" {
		t.Errorf("SubjectCN = %q, want operator", info.SubjectCN)
	}
	if info.Issuer != "CN=test-clients-ca" {
		t.Errorf("Issuer = %q, want CN=test-clients-ca", info.Issuer)
	}
	if !info.NotBefore.Equal(notBefore) || !info.NotAfter.Equal(notAfter) {
		t.Errorf("validity = %s..%s, want %s..%s", info.NotBefore, info.NotAfter, notBefore, notAfter)
	}
	if info.Remaining != 3*24*time.Hour {
		t.Errorf("Remaining = %s, want 72h", info.Remaining)
	}
	if !info.ExpiringSoon || info.Expired || info.NotYetValid {
		t.Errorf("flags = %+v, want only ExpiringSoon", info)
	}

	if _, err := InspectCertificateFile(keyPath, testNow); err == nil {
		t.Error("expected an error for a file with no CERTIFICATE block")
	}
	if _, err := InspectCertificateFile(filepath.Join(t.TempDir(), "missing.crt"), testNow); err == nil {
		t.Error("expected an error for a missing file")
	}
}

func TestInspectCertificate_StatusFlags(t *testing.T) {
	leaf := &x509.Certificate{
		NotBefore: testNow.Add(-time.Hour),
		NotAfter:  testNow.Add(time.Hour),
	}
	if info := InspectCertificate(leaf, testNow.Add(2*time.Hour)); !info.Expired || info.ExpiringSoon {
		t.Errorf("after NotAfter: %+v, want Expired only", info)
	}
	if info := InspectCertificate(leaf, testNow.Add(-2*time.Hour)); !info.NotYetValid || info.ExpiringSoon {
		t.Errorf("before NotBefore: %+v, want NotYetValid only", info)
	}
}

// issueTestCert writes a certificate from a fresh CA, its key and the CA's own
// certificate to a temporary directory. A handshake checks validity against the
// wall clock, so unlike writeClientKeypair it is valid now, not at testNow.
func issueTestCert(t *testing.T, usage x509.ExtKeyUsage, dnsNames ...string) (caPath, certPath, keyPath string) {
	t.Helper()
	newKey := func() *ecdsa.PrivateKey {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		return key
	}
	caKey, leafKey := newKey(), newKey()
	now := time.Now()
	ca := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test-ca"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(30 * 24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, ca, ca, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "leaf"},
		NotBefore:    ca.NotBefore,
		NotAfter:     ca.NotAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{usage},
		DNSNames:     dnsNames,
	}, ca, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(leafKey)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	write := func(name, blockType string, der []byte) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: blockType, Bytes: der}), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	return write("ca.crt", "CERTIFICATE", caDER), write("tls.crt", "CERTIFICATE", leafDER), write("tls.key", "EC PRIVATE KEY", keyDER)
}

// A node dialed on 127.0.0.1, as through kubectl port-forward, serves a
// certificate that lists only its Service name.
func TestBuildTransport_ServerNameOverMTLS(t *testing.T) {
	const serviceName = "dingo-node.cardano.svc"
	clusterCA, serverCert, serverKey := issueTestCert(t, x509.ExtKeyUsageServerAuth, serviceName)
	clientsCA, clientCert, clientKey := issueTestCert(t, x509.ExtKeyUsageClientAuth)

	pair, err := tls.LoadX509KeyPair(serverCert, serverKey)
	if err != nil {
		t.Fatal(err)
	}
	clientsPEM, err := os.ReadFile(clientsCA)
	if err != nil {
		t.Fatal(err)
	}
	clientPool := x509.NewCertPool()
	if !clientPool.AppendCertsFromPEM(clientsPEM) {
		t.Fatal("clients CA did not load")
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, r.TLS.PeerCertificates[0].Subject.CommonName)
	}))
	srv.TLS = &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{pair},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    clientPool,
	}
	srv.EnableHTTP2 = true
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	srv.StartTLS()
	t.Cleanup(srv.Close)

	get := func(caCert, serverName string) (string, error) {
		cfg := Config{
			Address: srv.Listener.Addr().String(), TLS: true, CACert: caCert, ServerName: serverName,
			ClientCert: clientCert, ClientKey: clientKey,
		}
		transport, err := buildTransport(cfg)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := (&http.Client{Transport: transport, Timeout: 10 * time.Second}).Get(serverBaseURL(cfg))
		if err != nil {
			return "", err
		}
		defer func() { _ = resp.Body.Close() }()
		body, err := io.ReadAll(resp.Body)
		return string(body), err
	}

	if body, err := get(clusterCA, serviceName); err != nil || body != "leaf" {
		t.Errorf("with the server name: body %q, error %v; want the client certificate accepted", body, err)
	}
	var hostErr x509.HostnameError
	if _, err := get(clusterCA, ""); !errors.As(err, &hostErr) {
		t.Errorf("without a server name: error = %v, want a hostname mismatch", err)
	}
	if _, err := get(clusterCA, "other.cardano.svc"); !errors.As(err, &hostErr) {
		t.Errorf("with another server name: error = %v, want a hostname mismatch", err)
	}
	// The clients CA in place of the cluster CA is what a re-import used to
	// leave in the profile.
	var unknownCA x509.UnknownAuthorityError
	if _, err := get(clientsCA, serviceName); !errors.As(err, &unknownCA) {
		t.Errorf("with the clients CA: error = %v, want an unknown authority", err)
	}
}

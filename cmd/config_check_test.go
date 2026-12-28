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

package cmd

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/blinklabs-io/dingoctl/internal/config"
	"go.yaml.in/yaml/v3"
)

// writeCheckProfile saves a config whose "node" profile uses files written
// from pki; a nil field leaves that file out of the profile.
func writeCheckProfile(t *testing.T, env *configCmdEnv, ca, cert, key []byte) config.Profile {
	t.Helper()
	dir := t.TempDir()
	p := config.Profile{Connect: "node.example.com:443", TLS: true, Timeout: 30 * time.Second, Output: "text"}
	write := func(name string, data []byte) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	if ca != nil {
		p.CACert = write("ca.crt", ca)
	}
	if cert != nil {
		p.ClientCert = write("tls.crt", cert)
	}
	if key != nil {
		p.ClientKey = write("tls.key", key)
	}
	cfg := config.Default()
	cfg.SetProfile("node", p)
	if err := cfg.SaveTo(env.configPath); err != nil {
		t.Fatal(err)
	}
	return p
}

func decodeCheckJSON(t *testing.T, env *configCmdEnv) configCheckResult {
	t.Helper()
	var res configCheckResult
	if err := json.Unmarshal(env.out.Bytes(), &res); err != nil {
		t.Fatalf("decoding JSON output %q: %v", env.out.String(), err)
	}
	return res
}

func TestConfigCheck_Plaintext(t *testing.T) {
	env := setupConfigCmdTest(t, "json")

	if err := executeConfigCmd(nil, "check"); err != nil {
		t.Fatalf("check failed: %v", err)
	}
	res := decodeCheckJSON(t, env)
	if res.Status != checkStatusPlaintext || res.Profile != "default" || res.TLS || res.NotAfter != nil {
		t.Errorf("unexpected result: %+v", res)
	}
}

func TestConfigCheck_ClientCertificateStatus(t *testing.T) {
	now := time.Now()
	tests := []struct {
		name       string
		notBefore  time.Time
		notAfter   time.Time
		wantStatus string
		wantErr    string
	}{
		{"valid", now.Add(-time.Hour), now.Add(90 * 24 * time.Hour), checkStatusValid, ""},
		{"expiring soon", now.Add(-time.Hour), now.Add(48 * time.Hour), checkStatusExpiringSoon, ""},
		{"expired", now.Add(-48 * time.Hour), now.Add(-time.Hour), checkStatusExpired, "expired at"},
		{"not yet valid", now.Add(time.Hour), now.Add(48 * time.Hour), checkStatusNotYetValid, "not valid until"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := setupConfigCmdTest(t, "json")
			pki := newTestPKI(t, "clients-ca", tt.notBefore, tt.notAfter)
			p := writeCheckProfile(t, env, pki.caPEM, pki.certPEM, pki.keyPEM)

			err := executeConfigCmd(nil, "check", "--profile", "node")
			if tt.wantErr == "" && err != nil {
				t.Fatalf("check failed: %v", err)
			}
			if tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr) ||
				!strings.Contains(err.Error(), p.ClientCert)) {
				t.Fatalf("error = %v, want one containing %q and the certificate path", err, tt.wantErr)
			}
			res := decodeCheckJSON(t, env)
			if res.Status != tt.wantStatus {
				t.Errorf("status = %q, want %q", res.Status, tt.wantStatus)
			}
			if res.SubjectCN != "operator" || res.Issuer != "CN=clients-ca" || res.Remaining == "" ||
				res.NotAfter == nil || !res.NotAfter.Equal(tt.notAfter.Truncate(time.Second)) ||
				res.NotBefore == nil || res.ClientCert != p.ClientCert || res.CACert != p.CACert {
				t.Errorf("unexpected result: %+v", res)
			}
		})
	}
}

func TestConfigCheck_TLSWithoutClientCertificate(t *testing.T) {
	env := setupConfigCmdTest(t, "json")
	writeCheckProfile(t, env, validPKI(t, "ca").caPEM, nil, nil)

	if err := executeConfigCmd(nil, "check", "--profile", "node"); err != nil {
		t.Fatalf("check failed: %v", err)
	}
	if res := decodeCheckJSON(t, env); res.Status != checkStatusValid || res.NotAfter != nil {
		t.Errorf("unexpected result: %+v", res)
	}
}

func TestConfigCheck_BrokenFilesFail(t *testing.T) {
	good := validPKI(t, "ca")
	other := validPKI(t, "ca")
	tests := []struct {
		name    string
		mutate  func(p config.Profile) config.Profile
		ca      []byte
		key     []byte
		wantErr string
	}{
		{"missing CA file", func(p config.Profile) config.Profile {
			p.CACert = filepath.Join(filepath.Dir(p.CACert), "absent.crt")
			return p
		}, good.caPEM, good.keyPEM, "reading CA cert"},
		{"unparsable CA file", nil, []byte("junk"), good.keyPEM, "no valid PEM certificates"},
		{"missing key file", func(p config.Profile) config.Profile {
			p.ClientKey = filepath.Join(filepath.Dir(p.ClientKey), "absent.key")
			return p
		}, good.caPEM, good.keyPEM, "loading mTLS keypair"},
		{"mismatched key", nil, good.caPEM, other.keyPEM, "loading mTLS keypair"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := setupConfigCmdTest(t, "json")
			p := writeCheckProfile(t, env, tt.ca, good.certPEM, tt.key)
			if tt.mutate != nil {
				cfg := config.Default()
				cfg.SetProfile("node", tt.mutate(p))
				if err := cfg.SaveTo(env.configPath); err != nil {
					t.Fatal(err)
				}
			}

			err := executeConfigCmd(nil, "check", "--profile", "node")
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("error = %v, want one containing %q", err, tt.wantErr)
			}
		})
	}
}

func TestConfigCheck_UnknownProfile(t *testing.T) {
	setupConfigCmdTest(t, "text")

	err := executeConfigCmd(nil, "check", "--profile", "absent")
	if err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("error = %v, want a missing-profile error", err)
	}
}

func TestConfigCheck_OutputFormats(t *testing.T) {
	for _, format := range []string{"text", "yaml", "table"} {
		t.Run(format, func(t *testing.T) {
			env := setupConfigCmdTest(t, format)
			pki := newTestPKI(t, "clients-ca", time.Now().Add(-time.Hour), time.Now().Add(48*time.Hour))
			writeCheckProfile(t, env, pki.caPEM, pki.certPEM, pki.keyPEM)

			if err := executeConfigCmd(nil, "check", "--profile", "node"); err != nil {
				t.Fatalf("check failed: %v", err)
			}
			out := env.out.String()
			for _, want := range []string{"node", "operator", checkStatusExpiringSoon} {
				if !strings.Contains(out, want) {
					t.Errorf("%s output %q does not contain %q", format, out, want)
				}
			}
			if format == "yaml" {
				var res map[string]any
				if err := yaml.Unmarshal(env.out.Bytes(), &res); err != nil || res["status"] != checkStatusExpiringSoon {
					t.Errorf("yaml output did not decode to status expiring_soon: %v %v", res, err)
				}
			}
		})
	}
}

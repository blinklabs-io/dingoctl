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
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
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
				!strings.Contains(err.Error(), strconv.Quote(p.ClientCert))) {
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
	corruptChain := filepath.Join(t.TempDir(), "chain.crt")
	if err := os.WriteFile(corruptChain, bytes.Join([][]byte{good.certPEM, corruptCertPEM}, nil), 0o600); err != nil {
		t.Fatal(err)
	}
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
		{"corrupt chain certificate", func(p config.Profile) config.Profile {
			p.ClientCert = corruptChain
			return p
		}, good.caPEM, good.keyPEM, "certificate 2 of the chain"},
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
			p := writeCheckProfile(t, env, pki.caPEM, pki.certPEM, pki.keyPEM)

			if err := executeConfigCmd(nil, "check", "--profile", "node"); err != nil {
				t.Fatalf("check failed: %v", err)
			}
			out := env.out.String()
			for _, want := range []string{
				"node", "operator", "CN=clients-ca", p.CACert, p.ClientCert, p.ClientKey, checkStatusExpiringSoon,
			} {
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

func TestConfigCheck_TableColumnsMatchRows(t *testing.T) {
	r := configCheckResult{
		Issuer: "CN=ca", Insecure: true, CACert: "ca.crt", ClientCert: "tls.crt", ClientKey: "tls.key",
		ServerName: "node.svc",
	}
	header, rows := r.TableHeader(), r.TableRows()
	if len(rows) != 1 || len(rows[0]) != len(header) {
		t.Fatalf("rows = %q, want one row with %d cells", rows, len(header))
	}
	got := map[string]string{}
	for i, name := range header {
		got[name] = rows[0][i]
	}
	for name, want := range map[string]string{
		"issuer": "CN=ca", "insecure": "true", "ca_cert": "ca.crt", "client_cert": "tls.crt", "client_key": "tls.key",
		"server_name": "node.svc",
	} {
		if got[name] != want {
			t.Errorf("column %q = %q, want %q", name, got[name], want)
		}
	}
}

func TestConfigCheck_ProfilePrecedence(t *testing.T) {
	tests := []struct {
		name string
		env  string
		args []string
		want string
	}{
		{"current profile", "", nil, "default"},
		{"environment over current profile", "mainnet", nil, "mainnet"},
		{"flag over environment", "mainnet", []string{"--profile", "preview"}, "preview"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := setupConfigCmdTest(t, "json")
			cfg := config.Default()
			cfg.SetProfile("mainnet", config.Profile{Connect: "mainnet.example.com:443"})
			cfg.SetProfile("preview", config.Profile{Connect: "preview.example.com:443"})
			if err := cfg.SaveTo(env.configPath); err != nil {
				t.Fatal(err)
			}
			t.Setenv("DINGOCTL_PROFILE", tt.env)

			if err := executeConfigCmd(nil, append([]string{"check"}, tt.args...)...); err != nil {
				t.Fatalf("check failed: %v", err)
			}
			if res := decodeCheckJSON(t, env); res.Profile != tt.want {
				t.Errorf("checked profile %q, want %q", res.Profile, tt.want)
			}
		})
	}
}

// useHomeDefaultConfig points the default config location at a temporary home
// directory, saves cfg there, and fails the test if anything in that config
// directory has changed by the end.
func useHomeDefaultConfig(t *testing.T, cfg *config.Config) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("DINGOCTL_CONFIG", "")
	path := config.GetConfigPath()
	if !strings.HasPrefix(path, home) {
		t.Fatalf("default config path %q is outside the test home %q", path, home)
	}
	if err := cfg.SaveTo(path); err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		assertFileContent(t, path, want)
		entries, err := os.ReadDir(filepath.Dir(path))
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 1 {
			t.Errorf("default config directory holds %v, want only the config file", entries)
		}
	})
}

func TestConfigCheck_HonorsConfigFlag(t *testing.T) {
	env := setupConfigCmdTest(t, "json")
	writeCheckProfile(t, env, []byte("junk"), nil, nil)
	home := config.Default()
	home.SetProfile("node", config.Profile{Connect: "home.example.com:443"})
	useHomeDefaultConfig(t, home)
	globalFlags.ConfigFile = env.configPath

	err := executeConfigCmd(nil, "check", "--profile", "node")
	if err == nil || !strings.Contains(err.Error(), "no valid PEM certificates") {
		t.Fatalf("error = %v, want the --config profile's CA error", err)
	}
}

func TestConfigSubcommands_HonorConfigFlag(t *testing.T) {
	env := setupConfigCmdTest(t, "text")
	selected := config.Default()
	selected.SetProfile("node", config.Profile{Connect: "selected.example.com:443"})
	if err := selected.SaveTo(env.configPath); err != nil {
		t.Fatal(err)
	}
	useHomeDefaultConfig(t, config.Default())
	globalFlags.ConfigFile = env.configPath

	steps := []struct {
		args []string
		want string
	}{
		{[]string{"path"}, env.configPath},
		{[]string{"list"}, "node"},
		{[]string{"use", "node"}, "node"},
		{[]string{"current"}, "node"},
		{[]string{"set", "connect", "changed.example.com:443"}, "changed.example.com:443"},
		{[]string{"get", "connect"}, "changed.example.com:443"},
		{[]string{"set", "server_name", "node.cardano.svc"}, "node.cardano.svc"},
		{[]string{"get", "server_name"}, "node.cardano.svc"},
		{[]string{"list", "--verbose"}, "node.cardano.svc"},
	}
	for _, step := range steps {
		env.out.Reset()
		if err := executeConfigCmd(nil, step.args...); err != nil {
			t.Fatalf("config %q failed: %v", step.args, err)
		}
		if !strings.Contains(env.out.String(), step.want) {
			t.Errorf("config %q printed %q, want it to contain %q", step.args, env.out.String(), step.want)
		}
	}
	got := loadTestConfig(t, env.configPath)
	if p := got.GetProfile("node"); got.CurrentProfile != "node" || p == nil || p.Connect != "changed.example.com:443" {
		t.Errorf("selected config was not updated: %+v", got)
	}
}

func TestConfigCheck_ServerName(t *testing.T) {
	const name = "dingo-node.cardano.svc"
	for _, format := range []string{"text", "table", "json", "yaml"} {
		t.Run(format, func(t *testing.T) {
			env := setupConfigCmdTest(t, format)
			writeCheckProfile(t, env, validPKI(t, "ca").caPEM, nil, nil)
			if err := executeConfigCmd(nil, "check", "--profile", "node"); err != nil {
				t.Fatalf("check failed: %v", err)
			}
			for _, label := range []string{"Server name", "server_name"} {
				// A table always has the column.
				if format != "table" && strings.Contains(env.out.String(), label) {
					t.Errorf("%s output shows an unset server name: %q", format, env.out.String())
				}
			}

			env.out.Reset()
			if err := executeConfigCmd(nil, "set", "--profile", "node", "server_name", name); err != nil {
				t.Fatal(err)
			}
			env.out.Reset()
			if err := executeConfigCmd(nil, "check", "--profile", "node"); err != nil {
				t.Fatalf("check failed: %v", err)
			}
			if !strings.Contains(env.out.String(), name) {
				t.Errorf("%s output %q does not contain %q", format, env.out.String(), name)
			}
			var res map[string]any
			switch format {
			case "json":
				if err := json.Unmarshal(env.out.Bytes(), &res); err != nil || res["server_name"] != name {
					t.Errorf("server_name = %v (%v), want %q", res["server_name"], err, name)
				}
			case "yaml":
				if err := yaml.Unmarshal(env.out.Bytes(), &res); err != nil || res["server_name"] != name {
					t.Errorf("server_name = %v (%v), want %q", res["server_name"], err, name)
				}
			}
		})
	}
}

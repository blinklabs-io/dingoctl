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
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/blinklabs-io/dingoctl/internal/config"
	"github.com/spf13/viper"
)

// resetForTest wipes the global Viper state and globalFlags so that each
// test starts from a clean slate.  It re-installs the env-prefix and
// AutomaticEnv so that env-var tests work correctly.
func resetForTest() {
	viper.Reset()
	viper.SetEnvPrefix("DINGOCTL")
	viper.AutomaticEnv()
	globalFlags = GlobalFlags{}
}

// TestPersistentPreRun_AllFieldsHydrated verifies that every field of
// globalFlags is populated from Viper (not left at its zero value when a
// value is present in Viper).
func TestPersistentPreRun_AllFieldsHydrated(t *testing.T) {
	resetForTest()

	wantConnect := "node.example.com:9090"
	wantTimeout := 10 * time.Second

	viper.Set("connect", wantConnect)
	viper.Set("tls", true)
	viper.Set("insecure", false)
	viper.Set("timeout", wantTimeout)
	viper.Set("verbose", true)
	viper.Set("quiet", false)
	viper.Set("output", "json")

	if err := persistentPreRun(nil, nil); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if globalFlags.Connect != wantConnect {
		t.Errorf("Connect: got %q, want %q", globalFlags.Connect, wantConnect)
	}
	if !globalFlags.TLS {
		t.Error("TLS: got false, want true")
	}
	if globalFlags.Insecure {
		t.Error("Insecure: got true, want false")
	}
	if globalFlags.Timeout != wantTimeout {
		t.Errorf("Timeout: got %v, want %v", globalFlags.Timeout, wantTimeout)
	}
	if !globalFlags.Verbose {
		t.Error("Verbose: got false, want true")
	}
	if globalFlags.Quiet {
		t.Error("Quiet: got true, want false")
	}
	if globalFlags.Output != "json" {
		t.Errorf("Output: got %q, want %q", globalFlags.Output, "json")
	}
}

// TestPersistentPreRun_InsecureSetsTLSInBothSources verifies that when
// insecure=true, TLS is forced to true in both globalFlags *and* Viper so
// that every consumer — regardless of which source it reads — sees the
// canonical value.
func TestPersistentPreRun_InsecureSetsTLSInBothSources(t *testing.T) {
	resetForTest()

	viper.Set("insecure", true)
	viper.Set("tls", false) // must be overridden by the insecure implication
	viper.Set("output", "text")

	if err := persistentPreRun(nil, nil); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if !globalFlags.TLS {
		t.Error("globalFlags.TLS: got false, want true (insecure implies tls)")
	}
	if !viper.GetBool("tls") {
		t.Error("viper tls: got false, want true (insecure implies tls)")
	}
}

// TestPersistentPreRun_InsecureViaEnv verifies that DINGOCTL_INSECURE=true
// (the env-var path) also triggers the insecure => tls implication.
func TestPersistentPreRun_InsecureViaEnv(t *testing.T) {
	resetForTest()
	t.Setenv("DINGOCTL_INSECURE", "true")
	viper.Set("output", "text")

	if err := persistentPreRun(nil, nil); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if !globalFlags.Insecure {
		t.Error("globalFlags.Insecure: got false, want true")
	}
	if !globalFlags.TLS {
		t.Error("globalFlags.TLS: got false, want true (insecure implies tls)")
	}
	if !viper.GetBool("tls") {
		t.Error("viper tls: got false, want true (insecure implies tls)")
	}
}

// TestPersistentPreRun_ConnectFromEnv verifies that DINGOCTL_CONNECT is
// reflected in globalFlags.Connect after persistentPreRun runs.
func TestPersistentPreRun_ConnectFromEnv(t *testing.T) {
	resetForTest()
	t.Setenv("DINGOCTL_CONNECT", "envnode:7070")
	viper.Set("output", "text")

	if err := persistentPreRun(nil, nil); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if globalFlags.Connect != "envnode:7070" {
		t.Errorf("Connect: got %q, want %q", globalFlags.Connect, "envnode:7070")
	}
}

// TestPersistentPreRun_TimeoutFromEnv verifies that DINGOCTL_TIMEOUT is
// reflected in globalFlags.Timeout after persistentPreRun runs.
func TestPersistentPreRun_TimeoutFromEnv(t *testing.T) {
	resetForTest()
	t.Setenv("DINGOCTL_TIMEOUT", "5s")
	viper.Set("output", "text")

	if err := persistentPreRun(nil, nil); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if globalFlags.Timeout != 5*time.Second {
		t.Errorf("Timeout: got %v, want 5s", globalFlags.Timeout)
	}
}

// TestPersistentPreRun_InvalidOutput verifies that an unrecognised output
// format value causes persistentPreRun to return an error.
func TestPersistentPreRun_InvalidOutput(t *testing.T) {
	resetForTest()
	viper.Set("output", "xml")

	err := persistentPreRun(nil, nil)
	if err == nil {
		t.Fatal("expected error for invalid output format, got nil")
	}
}

// setupRootCmdTest is setupConfigCmdTest for tests that run rootCmd itself.
// Flags set on rootCmd's tree outlast a test, so callers must not rely on a
// subcommand flag being unset after another run has set it.
func setupRootCmdTest(t *testing.T) *configCmdEnv {
	t.Helper()
	env := setupConfigCmdTest(t, "")
	resetForTest()
	rootCmd.SetOut(io.Discard)
	rootCmd.SetErr(io.Discard)
	t.Cleanup(func() {
		resetForTest()
		rootCmd.SetArgs(nil)
		rootCmd.SetOut(nil)
		rootCmd.SetErr(nil)
	})
	return env
}

func executeRootCmd(args ...string) error {
	rootCmd.SetArgs(args)
	return rootCmd.Execute()
}

func TestRootCmd_ImportCreatesProfileNamedByEnv(t *testing.T) {
	env := setupRootCmdTest(t)
	t.Setenv("DINGOCTL_PROFILE", "newprof")
	pki := validPKI(t, "ca")
	env.kubectl.objects["secret/client"] = secretJSON(t, "client", tlsSecretData(pki, true))

	if err := executeRootCmd("config", "import-k8s", "--secret", "client", "--profile", "newprof"); err != nil {
		t.Fatalf("import failed: %v", err)
	}
	assertFileContent(t, filepath.Join(env.configDir, "certs", "newprof", "tls.key"), pki.keyPEM)
	if loadTestConfig(t, env.configPath).GetProfile("newprof") == nil {
		t.Error("profile newprof was not saved")
	}
}

// The profile's server name must reach the flags GetClient builds from, and
// DINGOCTL_SERVER_NAME must win over it.
func TestPersistentPreRun_ServerNameFromProfile(t *testing.T) {
	t.Cleanup(resetForTest)
	path := filepath.Join(t.TempDir(), "config.yaml")
	cfg := config.Default()
	cfg.SetProfile("default", config.Profile{Connect: "127.0.0.1:3003", TLS: true, ServerName: "node.cardano.svc"})
	if err := cfg.SaveTo(path); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct{ env, want string }{
		{"", "node.cardano.svc"},
		{"other.cardano.svc", "other.cardano.svc"},
	} {
		resetForTest()
		viper.SetEnvKeyReplacer(strings.NewReplacer("-", "_"))
		t.Setenv("DINGOCTL_SERVER_NAME", tt.env)
		globalFlags.ConfigFile = path
		if err := persistentPreRun(nil, nil); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if globalFlags.ServerName != tt.want {
			t.Errorf("ServerName with env %q = %q, want %q", tt.env, globalFlags.ServerName, tt.want)
		}
	}
}

func TestRootCmd_MissingEnvProfile(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		wantErr bool
	}{
		{"config check of another profile", []string{"config", "check", "--profile", "node"}, false},
		{"config check of the missing profile", []string{"config", "check", "--profile", ""}, true},
		{"connecting command", []string{"status"}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := setupRootCmdTest(t)
			cfg := config.Default()
			cfg.SetProfile("node", config.Profile{Connect: "node.example.com:443"})
			if err := cfg.SaveTo(env.configPath); err != nil {
				t.Fatal(err)
			}
			t.Setenv("DINGOCTL_PROFILE", "missing")

			err := executeRootCmd(tt.args...)
			if !tt.wantErr {
				if err != nil {
					t.Fatalf("command failed: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), `profile "missing" does not exist`) {
				t.Fatalf("error = %v, want a missing-profile error", err)
			}
		})
	}
}

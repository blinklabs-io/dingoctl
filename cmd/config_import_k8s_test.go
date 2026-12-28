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
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"io/fs"
	"math/big"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/blinklabs-io/dingoctl/internal/config"
	"go.yaml.in/yaml/v3"
)

type testPKI struct {
	caPEM   []byte
	certPEM []byte
	keyPEM  []byte
}

// newTestPKI issues a client certificate with CN "operator", valid from
// notBefore to notAfter, from a fresh CA named caName.
func newTestPKI(t *testing.T, caName string, notBefore, notAfter time.Time) testPKI {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: caName},
		NotBefore:             time.Now().Add(-365 * 24 * time.Hour),
		NotAfter:              time.Now().Add(365 * 24 * time.Hour),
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
	return testPKI{
		caPEM:   pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}),
		certPEM: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER}),
		keyPEM:  pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}),
	}
}

func validPKI(t *testing.T, caName string) testPKI {
	t.Helper()
	return newTestPKI(t, caName, time.Now().Add(-time.Hour), time.Now().Add(90*24*time.Hour))
}

// fakeKubectl serves "get <kind> <name>" from objects keyed "<kind>/<name>"
// and records every argv it was called with.
type fakeKubectl struct {
	t       *testing.T
	calls   [][]string
	objects map[string][]byte
}

func (f *fakeKubectl) run(_ context.Context, args []string) ([]byte, error) {
	f.calls = append(f.calls, append([]string(nil), args...))
	for i, a := range args {
		if a == "get" && i+2 < len(args) {
			if obj, ok := f.objects[args[i+1]+"/"+args[i+2]]; ok {
				return obj, nil
			}
			return nil, errors.New(`Error from server (NotFound): "` + args[i+2] + `" not found`)
		}
	}
	f.t.Fatalf("unexpected kubectl argv: %q", args)
	return nil, nil
}

type configCmdEnv struct {
	out        *bytes.Buffer
	configDir  string
	configPath string
	kubectl    *fakeKubectl
}

// setupConfigCmdTest points the config at a temporary directory and replaces
// the kubectl runner and output writer. It mutates package globals, so
// callers must not use t.Parallel().
func setupConfigCmdTest(t *testing.T, format string) *configCmdEnv {
	t.Helper()
	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.yaml")
	t.Setenv("DINGOCTL_CONFIG", configPath)

	prevFlags := globalFlags
	globalFlags = GlobalFlags{Output: format}
	t.Cleanup(func() { globalFlags = prevFlags })

	var buf bytes.Buffer
	outputWriterForTest = &buf
	t.Cleanup(func() { outputWriterForTest = nil })

	fake := &fakeKubectl{t: t, objects: map[string][]byte{}}
	prevRunner := runKubectl
	runKubectl = fake.run
	t.Cleanup(func() { runKubectl = prevRunner })

	return &configCmdEnv{out: &buf, configDir: dir, configPath: configPath, kubectl: fake}
}

func executeConfigCmd(stdin io.Reader, args ...string) error {
	cmd := newConfigCmd()
	cmd.SetArgs(args)
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	if stdin != nil {
		cmd.SetIn(stdin)
	}
	return cmd.Execute()
}

// secretJSON renders a Secret as kubectl -o json does, with base64 data.
func secretJSON(t *testing.T, name string, data map[string][]byte) []byte {
	t.Helper()
	encoded := map[string]string{}
	for k, v := range data {
		encoded[k] = base64.StdEncoding.EncodeToString(v)
	}
	out, err := json.MarshalIndent(map[string]any{
		"apiVersion": "v1",
		"kind":       "Secret",
		"type":       "kubernetes.io/tls",
		"metadata":   map[string]any{"name": name},
		"data":       encoded,
	}, "", "    ")
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func configMapJSON(t *testing.T, name string, data map[string]string, binaryData map[string][]byte) []byte {
	t.Helper()
	obj := map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata":   map[string]any{"name": name},
	}
	if data != nil {
		obj["data"] = data
	}
	if binaryData != nil {
		encoded := map[string]string{}
		for k, v := range binaryData {
			encoded[k] = base64.StdEncoding.EncodeToString(v)
		}
		obj["binaryData"] = encoded
	}
	out, err := json.Marshal(obj)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func tlsSecretData(p testPKI, withCA bool) map[string][]byte {
	data := map[string][]byte{"tls.crt": p.certPEM, "tls.key": p.keyPEM}
	if withCA {
		data["ca.crt"] = p.caPEM
	}
	return data
}

func loadTestConfig(t *testing.T, path string) *config.Config {
	t.Helper()
	cfg, err := config.LoadFrom(path)
	if err != nil {
		t.Fatalf("loading saved config: %v", err)
	}
	return cfg
}

func assertFileContent(t *testing.T, path string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading %s: %v", path, err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("%s content does not match the source", path)
	}
}

func assertMode(t *testing.T, path string, want fs.FileMode) {
	t.Helper()
	if runtime.GOOS == "windows" {
		return
	}
	fi, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := fi.Mode().Perm(); got != want {
		t.Errorf("%s mode = %o, want %o", path, got, want)
	}
}

func assertNoImport(t *testing.T, env *configCmdEnv) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(env.configDir, "certs")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("certs directory exists after a failed import (stat err: %v)", err)
	}
	if _, err := os.Stat(env.configPath); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("config file written after a failed import (stat err: %v)", err)
	}
}

func TestImportK8s_SecretViaKubectl(t *testing.T) {
	env := setupConfigCmdTest(t, "json")
	pki := validPKI(t, "cluster-ca")
	env.kubectl.objects["secret/dingoctl-client"] = secretJSON(t, "dingoctl-client", tlsSecretData(pki, true))

	err := executeConfigCmd(nil, "import-k8s",
		"--secret", "dingoctl-client",
		"-n", "dingo",
		"--context", "ctx-a",
		"--kubeconfig", "/kube/config",
		"--connect", "bark.example.com:443",
		"--use",
	)
	if err != nil {
		t.Fatalf("import failed: %v", err)
	}

	wantArgv := [][]string{{
		"--context=ctx-a", "--kubeconfig=/kube/config", "--namespace=dingo",
		"get", "secret", "dingoctl-client", "--output=json",
	}}
	if !reflect.DeepEqual(env.kubectl.calls, wantArgv) {
		t.Errorf("kubectl argv = %q, want %q", env.kubectl.calls, wantArgv)
	}

	profileDir := filepath.Join(env.configDir, "certs", "dingoctl-client")
	assertMode(t, filepath.Join(env.configDir, "certs"), 0o700)
	assertMode(t, profileDir, 0o700)
	for name, want := range map[string][]byte{"ca.crt": pki.caPEM, "tls.crt": pki.certPEM, "tls.key": pki.keyPEM} {
		path := filepath.Join(profileDir, name)
		assertFileContent(t, path, want)
		assertMode(t, path, 0o600)
	}

	cfg := loadTestConfig(t, env.configPath)
	if cfg.CurrentProfile != "dingoctl-client" {
		t.Errorf("current profile = %q, want dingoctl-client", cfg.CurrentProfile)
	}
	want := config.Profile{
		Connect:    "bark.example.com:443",
		TLS:        true,
		CACert:     filepath.Join(profileDir, "ca.crt"),
		ClientCert: filepath.Join(profileDir, "tls.crt"),
		ClientKey:  filepath.Join(profileDir, "tls.key"),
		Timeout:    30 * time.Second,
		Output:     "text",
	}
	if got := cfg.GetProfile("dingoctl-client"); got == nil || *got != want {
		t.Errorf("profile = %+v, want %+v", got, want)
	}

	var res importK8sResult
	if err := json.Unmarshal(env.out.Bytes(), &res); err != nil {
		t.Fatalf("decoding JSON output %q: %v", env.out.String(), err)
	}
	if res.Profile != "dingoctl-client" || !res.Current || res.SubjectCN != "operator" ||
		res.Issuer != "CN=cluster-ca" || res.Connect != "bark.example.com:443" || res.NotAfter.IsZero() ||
		res.ClientKey != want.ClientKey {
		t.Errorf("unexpected result: %+v", res)
	}
}

func TestImportK8s_KubectlArgvWithoutOptionalFlags(t *testing.T) {
	env := setupConfigCmdTest(t, "text")
	env.kubectl.objects["secret/client"] = secretJSON(t, "client", tlsSecretData(validPKI(t, "ca"), true))

	if err := executeConfigCmd(nil, "import-k8s", "--secret", "client"); err != nil {
		t.Fatalf("import failed: %v", err)
	}
	want := [][]string{{"get", "secret", "client", "--output=json"}}
	if !reflect.DeepEqual(env.kubectl.calls, want) {
		t.Errorf("kubectl argv = %q, want %q", env.kubectl.calls, want)
	}
	cfg := loadTestConfig(t, env.configPath)
	if cfg.CurrentProfile != "default" {
		t.Errorf("current profile changed to %q without --use", cfg.CurrentProfile)
	}
	if p := cfg.GetProfile("client"); p == nil || p.Connect != "localhost:8080" {
		t.Errorf("new profile without --connect = %+v, want connect localhost:8080", p)
	}
}

func TestImportK8s_CAConfigMap(t *testing.T) {
	tests := []struct {
		name   string
		object func(t *testing.T, ca []byte) []byte
	}{
		{"data", func(t *testing.T, ca []byte) []byte {
			return configMapJSON(t, "trust", map[string]string{"bundle.pem": string(ca)}, nil)
		}},
		{"binaryData", func(t *testing.T, ca []byte) []byte {
			return configMapJSON(t, "trust", nil, map[string][]byte{"bundle.pem": ca})
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := setupConfigCmdTest(t, "text")
			client := validPKI(t, "clients-ca")
			server := validPKI(t, "cluster-ca")
			env.kubectl.objects["secret/client"] = secretJSON(t, "client", tlsSecretData(client, false))
			env.kubectl.objects["configmap/trust"] = tt.object(t, server.caPEM)

			err := executeConfigCmd(nil, "import-k8s", "--secret", "client", "-n", "dingo",
				"--ca-configmap", "trust", "--ca-key", "bundle.pem")
			if err != nil {
				t.Fatalf("import failed: %v", err)
			}
			want := [][]string{
				{"--namespace=dingo", "get", "secret", "client", "--output=json"},
				{"--namespace=dingo", "get", "configmap", "trust", "--output=json"},
			}
			if !reflect.DeepEqual(env.kubectl.calls, want) {
				t.Errorf("kubectl argv = %q, want %q", env.kubectl.calls, want)
			}
			assertFileContent(t, filepath.Join(env.configDir, "certs", "client", "ca.crt"), server.caPEM)
		})
	}
}

func TestImportK8s_CASecretOverridesSecretCA(t *testing.T) {
	env := setupConfigCmdTest(t, "text")
	client := validPKI(t, "clients-ca")
	server := validPKI(t, "cluster-ca")
	env.kubectl.objects["secret/client"] = secretJSON(t, "client", tlsSecretData(client, true))
	env.kubectl.objects["secret/cluster-ca"] = secretJSON(t, "cluster-ca", map[string][]byte{"ca.crt": server.caPEM})

	if err := executeConfigCmd(nil, "import-k8s", "--secret", "client", "--ca-secret", "cluster-ca"); err != nil {
		t.Fatalf("import failed: %v", err)
	}
	if len(env.kubectl.calls) != 2 {
		t.Fatalf("kubectl calls = %q, want two", env.kubectl.calls)
	}
	assertFileContent(t, filepath.Join(env.configDir, "certs", "client", "ca.crt"), server.caPEM)
}

func TestImportK8s_CAFileOverridesKubernetesSources(t *testing.T) {
	env := setupConfigCmdTest(t, "text")
	client := validPKI(t, "clients-ca")
	server := validPKI(t, "cluster-ca")
	env.kubectl.objects["secret/client"] = secretJSON(t, "client", tlsSecretData(client, true))
	caFile := filepath.Join(t.TempDir(), "server-ca.pem")
	if err := os.WriteFile(caFile, server.caPEM, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := executeConfigCmd(nil, "import-k8s", "--secret", "client", "--ca-file", caFile); err != nil {
		t.Fatalf("import failed: %v", err)
	}
	if len(env.kubectl.calls) != 1 {
		t.Errorf("kubectl calls = %q, want only the client Secret", env.kubectl.calls)
	}
	assertFileContent(t, filepath.Join(env.configDir, "certs", "client", "ca.crt"), server.caPEM)
}

func TestImportK8s_MissingCAFails(t *testing.T) {
	env := setupConfigCmdTest(t, "text")
	env.kubectl.objects["secret/client"] = secretJSON(t, "client", tlsSecretData(validPKI(t, "ca"), false))

	err := executeConfigCmd(nil, "import-k8s", "--secret", "client")
	if err == nil {
		t.Fatal("expected an error when no CA bundle is available")
	}
	for _, want := range []string{"ca.crt", "--ca-configmap", "--ca-secret", "--ca-file"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}
	assertNoImport(t, env)
}

func TestImportK8s_CAKeyMissingFromSeparateSource(t *testing.T) {
	env := setupConfigCmdTest(t, "text")
	env.kubectl.objects["secret/client"] = secretJSON(t, "client", tlsSecretData(validPKI(t, "ca"), true))
	env.kubectl.objects["configmap/trust"] = configMapJSON(t, "trust", map[string]string{"other.pem": "x"}, nil)

	err := executeConfigCmd(nil, "import-k8s", "--secret", "client", "--ca-configmap", "trust")
	if err == nil || !strings.Contains(err.Error(), `"ca.crt"`) {
		t.Fatalf("error = %v, want one naming the missing ca.crt key", err)
	}
	assertNoImport(t, env)
}

func TestImportK8s_FromFileYAMLStringData(t *testing.T) {
	env := setupConfigCmdTest(t, "text")
	pki := validPKI(t, "ca")
	manifest, err := yaml.Marshal(map[string]any{
		"apiVersion": "v1",
		"kind":       "Secret",
		"metadata":   map[string]any{"name": "client-tls", "namespace": "dingo"},
		"stringData": map[string]string{
			"tls.crt": string(pki.certPEM),
			"tls.key": string(pki.keyPEM),
			"ca.crt":  string(pki.caPEM),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "secret.yaml")
	if err := os.WriteFile(path, manifest, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := executeConfigCmd(nil, "import-k8s", "--from-file", path); err != nil {
		t.Fatalf("import failed: %v", err)
	}
	if len(env.kubectl.calls) != 0 {
		t.Errorf("kubectl was called for --from-file: %q", env.kubectl.calls)
	}
	assertFileContent(t, filepath.Join(env.configDir, "certs", "client-tls", "tls.key"), pki.keyPEM)
	if loadTestConfig(t, env.configPath).GetProfile("client-tls") == nil {
		t.Error("profile was not named after metadata.name")
	}
}

func TestImportK8s_FromStdinJSON(t *testing.T) {
	env := setupConfigCmdTest(t, "text")
	pki := validPKI(t, "ca")
	manifest := bytes.ReplaceAll(secretJSON(t, "client.tls", tlsSecretData(pki, true)), []byte("    "), []byte("\t"))

	if err := executeConfigCmd(bytes.NewReader(manifest), "import-k8s", "--from-file", "-", "--profile", "mainnet"); err != nil {
		t.Fatalf("import failed: %v", err)
	}
	assertFileContent(t, filepath.Join(env.configDir, "certs", "mainnet", "tls.crt"), pki.certPEM)
}

func TestImportK8s_StringDataTakesPrecedenceOverData(t *testing.T) {
	env := setupConfigCmdTest(t, "text")
	pki := validPKI(t, "ca")
	other := validPKI(t, "ca")
	manifest, err := json.Marshal(map[string]any{
		"kind":     "Secret",
		"metadata": map[string]any{"name": "client"},
		"data": map[string]string{
			"tls.crt": base64.StdEncoding.EncodeToString(pki.certPEM),
			"tls.key": base64.StdEncoding.EncodeToString(other.keyPEM),
			"ca.crt":  base64.StdEncoding.EncodeToString(pki.caPEM),
		},
		"stringData": map[string]string{"tls.key": string(pki.keyPEM)},
	})
	if err != nil {
		t.Fatal(err)
	}

	if err := executeConfigCmd(bytes.NewReader(manifest), "import-k8s", "--from-file", "-"); err != nil {
		t.Fatalf("import failed: %v", err)
	}
	assertFileContent(t, filepath.Join(env.configDir, "certs", "client", "tls.key"), pki.keyPEM)
}

func TestImportK8s_InvalidMaterialWritesNothing(t *testing.T) {
	good := validPKI(t, "ca")
	other := validPKI(t, "ca")
	expired := newTestPKI(t, "ca", time.Now().Add(-48*time.Hour), time.Now().Add(-time.Hour))
	notYetValid := newTestPKI(t, "ca", time.Now().Add(time.Hour), time.Now().Add(48*time.Hour))
	keyAsCA := append(append([]byte{}, good.caPEM...), good.keyPEM...)
	truncatedCA := append(append([]byte{}, good.caPEM...), []byte("-----BEGIN CERTIFICATE-----\nMIIB")...)
	truncatedCert := append(append([]byte{}, good.certPEM...), []byte("-----BEGIN CERTIFICATE-----\nMIIB")...)

	tests := []struct {
		name    string
		data    map[string][]byte
		wantErr string
	}{
		{"mismatched key", map[string][]byte{"tls.crt": good.certPEM, "tls.key": other.keyPEM, "ca.crt": good.caPEM}, "keypair"},
		{"missing key", map[string][]byte{"tls.crt": good.certPEM, "ca.crt": good.caPEM}, `"tls.key"`},
		{"missing certificate", map[string][]byte{"tls.key": good.keyPEM, "ca.crt": good.caPEM}, `"tls.crt"`},
		{"CA not PEM", map[string][]byte{"tls.crt": good.certPEM, "tls.key": good.keyPEM, "ca.crt": []byte("not a certificate")}, "no PEM certificates"},
		{"CA with private key", map[string][]byte{"tls.crt": good.certPEM, "tls.key": good.keyPEM, "ca.crt": keyAsCA}, "only certificates"},
		{"CA with truncated second certificate", map[string][]byte{"tls.crt": good.certPEM, "tls.key": good.keyPEM, "ca.crt": truncatedCA}, "trailing or truncated PEM data"},
		{"client cert with truncated chain", map[string][]byte{"tls.crt": truncatedCert, "tls.key": good.keyPEM, "ca.crt": good.caPEM}, "trailing or truncated PEM data"},
		{"corrupt CA certificate", map[string][]byte{
			"tls.crt": good.certPEM, "tls.key": good.keyPEM,
			"ca.crt": pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("garbage")}),
		}, "CA bundle certificate 1"},
		{"expired certificate", tlsSecretData(expired, true), "expired"},
		{"not yet valid certificate", tlsSecretData(notYetValid, true), "not valid until"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := setupConfigCmdTest(t, "text")
			env.kubectl.objects["secret/client"] = secretJSON(t, "client", tt.data)

			err := executeConfigCmd(nil, "import-k8s", "--secret", "client")
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("error = %v, want one containing %q", err, tt.wantErr)
			}
			assertNoImport(t, env)
		})
	}
}

func TestImportK8s_RejectsUnsafeProfileNames(t *testing.T) {
	tests := []struct {
		name string
		args []string
	}{
		{"empty", []string{"--profile", ""}},
		{"dot", []string{"--profile", "."}},
		{"dot dot", []string{"--profile", ".."}},
		{"slash", []string{"--profile", "../escape"}},
		{"backslash", []string{"--profile", `a\b`}},
		{"NUL", []string{"--profile", "a\x00b"}},
		{"uppercase", []string{"--profile", "Prod"}},
		{"dotted", []string{"--profile", "a.b"}},
		{"dotted Secret name as default", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := setupConfigCmdTest(t, "text")
			env.kubectl.objects["secret/client.tls"] = secretJSON(t, "client.tls", tlsSecretData(validPKI(t, "ca"), true))

			args := append([]string{"import-k8s", "--secret", "client.tls"}, tt.args...)
			err := executeConfigCmd(nil, args...)
			if err == nil || !strings.Contains(err.Error(), "profile name") {
				t.Fatalf("error = %v, want a profile name error", err)
			}
			assertNoImport(t, env)
		})
	}
}

func TestImportK8s_RejectsInvalidFlagValues(t *testing.T) {
	tests := []struct {
		name string
		args []string
	}{
		{"secret starting with dash", []string{"--secret=--kubeconfig=evil"}},
		{"uppercase secret", []string{"--secret", "Client"}},
		{"namespace with dot", []string{"--secret", "client", "-n", "a.b"}},
		{"ca-configmap starting with dash", []string{"--secret", "client", "--ca-configmap", "-x"}},
		{"ca-secret with slash", []string{"--secret", "client", "--ca-secret", "a/b"}},
		{"ca-key with slash", []string{"--secret", "client", "--ca-key", "a/b"}},
		{"connect without port", []string{"--secret", "client", "--connect", "bark.example.com"}},
		{"secret and from-file", []string{"--secret", "client", "--from-file", "x.yaml"}},
		{"neither secret nor from-file", nil},
		{"two CA sources", []string{"--secret", "client", "--ca-file", "ca.pem", "--ca-configmap", "trust"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := setupConfigCmdTest(t, "text")
			if err := executeConfigCmd(nil, append([]string{"import-k8s"}, tt.args...)...); err == nil {
				t.Fatal("expected an error")
			}
			if len(env.kubectl.calls) != 0 {
				t.Errorf("kubectl was called: %q", env.kubectl.calls)
			}
			assertNoImport(t, env)
		})
	}
}

func TestImportK8s_KubectlErrorPropagates(t *testing.T) {
	env := setupConfigCmdTest(t, "text")

	err := executeConfigCmd(nil, "import-k8s", "--secret", "absent")
	if err == nil || !strings.Contains(err.Error(), "NotFound") {
		t.Fatalf("error = %v, want the kubectl NotFound error", err)
	}
	assertNoImport(t, env)
}

func TestImportK8s_PreservesExistingProfileSettings(t *testing.T) {
	env := setupConfigCmdTest(t, "json")
	cfg := config.Default()
	cfg.SetProfile("prod", config.Profile{
		Connect:  "node.example.com:443",
		Insecure: true,
		Timeout:  90 * time.Second,
		Output:   "json",
	})
	if err := cfg.SaveTo(env.configPath); err != nil {
		t.Fatal(err)
	}
	env.kubectl.objects["secret/client"] = secretJSON(t, "client", tlsSecretData(validPKI(t, "ca"), true))

	if err := executeConfigCmd(nil, "import-k8s", "--secret", "client", "--profile", "prod"); err != nil {
		t.Fatalf("import failed: %v", err)
	}
	got := loadTestConfig(t, env.configPath)
	p := got.GetProfile("prod")
	if p == nil || p.Connect != "node.example.com:443" || p.Timeout != 90*time.Second ||
		p.Output != "json" || !p.TLS || p.Insecure {
		t.Errorf("profile = %+v, want connect/timeout/output kept, tls on and insecure off", p)
	}
	if got.CurrentProfile != "default" || got.GetProfile("default") == nil {
		t.Errorf("other profiles or the current profile changed: %+v", got)
	}
	var res importK8sResult
	if err := json.Unmarshal(env.out.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if res.Current {
		t.Error("result reports the profile as current without --use")
	}
}

func TestImportK8s_RefusesSymlinks(t *testing.T) {
	tests := []struct {
		name  string
		plant func(t *testing.T, certsDir, outside string)
	}{
		{"profile directory", func(t *testing.T, certsDir, outside string) {
			if err := os.Symlink(outside, filepath.Join(certsDir, "client")); err != nil {
				t.Skipf("symlinks unavailable: %v", err)
			}
		}},
		{"key file", func(t *testing.T, certsDir, outside string) {
			profileDir := filepath.Join(certsDir, "client")
			if err := os.Mkdir(profileDir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join(outside, "victim"), filepath.Join(profileDir, "tls.key")); err != nil {
				t.Skipf("symlinks unavailable: %v", err)
			}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := setupConfigCmdTest(t, "text")
			env.kubectl.objects["secret/client"] = secretJSON(t, "client", tlsSecretData(validPKI(t, "ca"), true))
			certsDir := filepath.Join(env.configDir, "certs")
			if err := os.Mkdir(certsDir, 0o700); err != nil {
				t.Fatal(err)
			}
			outside := t.TempDir()
			victim := filepath.Join(outside, "victim")
			if err := os.WriteFile(victim, []byte("untouched"), 0o600); err != nil {
				t.Fatal(err)
			}
			tt.plant(t, certsDir, outside)

			err := executeConfigCmd(nil, "import-k8s", "--secret", "client")
			if err == nil || !strings.Contains(err.Error(), "symlink") {
				t.Fatalf("error = %v, want a symlink refusal", err)
			}
			assertFileContent(t, victim, []byte("untouched"))
			entries, err := os.ReadDir(outside)
			if err != nil {
				t.Fatal(err)
			}
			if len(entries) != 1 {
				t.Errorf("files written outside the config directory: %v", entries)
			}
			if _, err := os.Lstat(filepath.Join(certsDir, "client", "ca.crt")); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("ca.crt written before the refusal (stat err: %v)", err)
			}
			if _, err := os.Stat(env.configPath); !errors.Is(err, fs.ErrNotExist) {
				t.Error("config saved after a refused write")
			}
		})
	}
}

func TestImportK8s_ReimportReplacesFiles(t *testing.T) {
	env := setupConfigCmdTest(t, "text")
	first := validPKI(t, "ca")
	second := validPKI(t, "ca")
	for _, pki := range []testPKI{first, second} {
		env.kubectl.objects["secret/client"] = secretJSON(t, "client", tlsSecretData(pki, true))
		if err := executeConfigCmd(nil, "import-k8s", "--secret", "client"); err != nil {
			t.Fatalf("import failed: %v", err)
		}
	}
	profileDir := filepath.Join(env.configDir, "certs", "client")
	assertFileContent(t, filepath.Join(profileDir, "tls.key"), second.keyPEM)
	entries, err := os.ReadDir(profileDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 3 {
		t.Errorf("profile directory holds %d entries, want 3 (temporary files left behind?)", len(entries))
	}
}

func TestImportK8s_OutputFormats(t *testing.T) {
	for _, format := range []string{"text", "yaml", "table"} {
		t.Run(format, func(t *testing.T) {
			env := setupConfigCmdTest(t, format)
			env.kubectl.objects["secret/client"] = secretJSON(t, "client", tlsSecretData(validPKI(t, "cluster-ca"), true))

			if err := executeConfigCmd(nil, "import-k8s", "--secret", "client"); err != nil {
				t.Fatalf("import failed: %v", err)
			}
			out := env.out.String()
			for _, want := range []string{"client", "operator", "CN=cluster-ca", filepath.Join("certs", "client", "tls.key")} {
				if !strings.Contains(out, want) {
					t.Errorf("%s output %q does not contain %q", format, out, want)
				}
			}
			if format == "yaml" {
				var res map[string]any
				if err := yaml.Unmarshal(env.out.Bytes(), &res); err != nil || res["subject_cn"] != "operator" {
					t.Errorf("yaml output did not decode to subject_cn operator: %v %v", res, err)
				}
			}
		})
	}
}

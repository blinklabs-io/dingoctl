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
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/blinklabs-io/dingoctl/internal/config"
	"go.yaml.in/yaml/v3"
)

// corruptCertPEM is a complete CERTIFICATE block that holds no certificate.
var corruptCertPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("garbage")})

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

// configCertsDir is the directory holding the imported profiles of configPath.
func (e *configCmdEnv) configCertsDir() string {
	return filepath.Join(e.configDir, "certs", "config.yaml")
}

func (e *configCmdEnv) profileDir(name string) string {
	return filepath.Join(e.configCertsDir(), name)
}

// setupConfigCmdTest points the config at a temporary directory and replaces
// the kubectl runner and output writer. It mutates package globals, so
// callers must not use t.Parallel().
func setupConfigCmdTest(t *testing.T, format string) *configCmdEnv {
	t.Helper()
	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.yaml")
	t.Setenv("DINGOCTL_CONFIG", configPath)
	t.Setenv("DINGOCTL_PROFILE", "")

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

	profileDir := env.profileDir("dingoctl-client")
	assertMode(t, filepath.Join(env.configDir, "certs"), 0o700)
	assertMode(t, env.configCertsDir(), 0o700)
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
			assertFileContent(t, filepath.Join(env.profileDir("client"), "ca.crt"), server.caPEM)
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
	assertFileContent(t, filepath.Join(env.profileDir("client"), "ca.crt"), server.caPEM)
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
	assertFileContent(t, filepath.Join(env.profileDir("client"), "ca.crt"), server.caPEM)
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
	assertFileContent(t, filepath.Join(env.profileDir("client-tls"), "tls.key"), pki.keyPEM)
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
	assertFileContent(t, filepath.Join(env.profileDir("mainnet"), "tls.crt"), pki.certPEM)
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
	assertFileContent(t, filepath.Join(env.profileDir("client"), "tls.key"), pki.keyPEM)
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
			"ca.crt": corruptCertPEM,
		}, "CA bundle certificate 1"},
		{"corrupt chain certificate", map[string][]byte{
			"tls.crt": bytes.Join([][]byte{good.certPEM, corruptCertPEM}, nil), "tls.key": good.keyPEM, "ca.crt": good.caPEM,
		}, "certificate 2 of the chain"},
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

func TestImportK8s_MalformedPEMWritesNothing(t *testing.T) {
	good := validPKI(t, "ca")
	fragments := map[string]string{
		"truncated block": "-----BEGIN CERTIFICATE-----\nMIIB\n",
		"broken header":   "-----BEGIN CERTIFICATE\nMIIB\n-----END CERTIFICATE-----\n",
		"orphan end":      "-----END CERTIFICATE-----\n",
		// The TLS loader finds a BEGIN line only at the start of a line.
		"indented block": "  " + string(good.caPEM),
	}
	for _, key := range []string{"ca.crt", "tls.crt", "tls.key"} {
		valid := tlsSecretData(good, true)[key]
		for name, fragment := range fragments {
			for position, value := range map[string][]byte{
				"prefix": bytes.Join([][]byte{[]byte(fragment), valid}, nil),
				"middle": bytes.Join([][]byte{valid, []byte(fragment), valid}, nil),
				"suffix": bytes.Join([][]byte{valid, []byte(fragment)}, nil),
			} {
				t.Run(key+"/"+name+"/"+position, func(t *testing.T) {
					env := setupConfigCmdTest(t, "text")
					data := tlsSecretData(good, true)
					data[key] = value
					env.kubectl.objects["secret/client"] = secretJSON(t, "client", data)

					err := executeConfigCmd(nil, "import-k8s", "--secret", "client")
					if err == nil || !strings.Contains(err.Error(), "malformed, trailing or truncated PEM data") {
						t.Fatalf("error = %v, want a malformed PEM error", err)
					}
					assertNoImport(t, env)
				})
			}
		}
	}
}

func TestImportK8s_AcceptsMultiBlockPEM(t *testing.T) {
	env := setupConfigCmdTest(t, "text")
	pki := validPKI(t, "ca")
	other := validPKI(t, "other-ca")
	params := pem.EncodeToMemory(&pem.Block{Type: "EC PARAMETERS", Bytes: []byte{0x06, 0x01, 0x00}})
	crlf := func(b []byte) []byte { return bytes.ReplaceAll(b, []byte("\n"), []byte("\r\n")) }
	data := map[string][]byte{
		"tls.crt": bytes.Join([][]byte{pki.certPEM, pki.caPEM}, []byte("\n\n")),
		"tls.key": append(params, pki.keyPEM...),
		"ca.crt":  bytes.Join([][]byte{[]byte("\n \n"), crlf(pki.caPEM), bytes.TrimSpace(other.caPEM)}, nil),
	}
	env.kubectl.objects["secret/client"] = secretJSON(t, "client", data)

	if err := executeConfigCmd(nil, "import-k8s", "--secret", "client"); err != nil {
		t.Fatalf("import failed: %v", err)
	}
	for name, want := range data {
		assertFileContent(t, filepath.Join(env.profileDir("client"), name), want)
	}
}

func TestImportK8s_AcceptsAnnotatedPEM(t *testing.T) {
	env := setupConfigCmdTest(t, "text")
	pki := validPKI(t, "ca")
	other := validPKI(t, "other-ca")
	bag := []byte("Bag Attributes\n    friendlyName: operator\n    localKeyID: 54 69 6D 65\n" +
		"subject=CN = operator\nissuer=CN = ca\n")
	opensslText := []byte("Certificate:\n    Data:\n        Version: 3 (0x2)\n        Issuer: CN=other-ca\n")
	data := map[string][]byte{
		"tls.crt": bytes.Join([][]byte{bag, pki.certPEM, bag, pki.caPEM}, nil),
		"tls.key": bytes.Join([][]byte{bag, pki.keyPEM}, nil),
		"ca.crt": bytes.Join([][]byte{
			[]byte("# Cluster CA\n"), pki.caPEM, []byte("\n# Other CA\n"), opensslText, other.caPEM, []byte("# end of bundle\n"),
		}, nil),
	}
	env.kubectl.objects["secret/client"] = secretJSON(t, "client", data)

	if err := executeConfigCmd(nil, "import-k8s", "--secret", "client"); err != nil {
		t.Fatalf("import failed: %v", err)
	}
	for name, want := range data {
		assertFileContent(t, filepath.Join(env.profileDir("client"), name), want)
	}
}

func TestImportK8s_RejectsPEMHeaders(t *testing.T) {
	good := validPKI(t, "ca")
	for _, key := range []string{"ca.crt", "tls.crt", "tls.key"} {
		t.Run(key, func(t *testing.T) {
			env := setupConfigCmdTest(t, "text")
			data := tlsSecretData(good, true)
			block, _ := pem.Decode(data[key])
			if block == nil {
				t.Fatal("test material is not PEM")
			}
			block.Headers = map[string]string{"Proc-Type": "4,ENCRYPTED", "DEK-Info": "AES-256-CBC,00"}
			withHeaders := pem.EncodeToMemory(block)
			if key != "tls.key" {
				withHeaders = append(slices.Clone(data[key]), withHeaders...)
			}
			data[key] = withHeaders
			env.kubectl.objects["secret/client"] = secretJSON(t, "client", data)

			err := executeConfigCmd(nil, "import-k8s", "--secret", "client")
			if err == nil || !strings.Contains(err.Error(), "has headers") {
				t.Fatalf("error = %v, want a PEM header error", err)
			}
			assertNoImport(t, env)
		})
	}
}

func TestImportK8s_KeepsExistingCertsDirectoryMode(t *testing.T) {
	env := setupConfigCmdTest(t, "text")
	certsDir := filepath.Join(env.configDir, "certs")
	if err := os.Mkdir(certsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Mkdir is subject to the umask.
	if err := os.Chmod(certsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	env.kubectl.objects["secret/client"] = secretJSON(t, "client", tlsSecretData(validPKI(t, "ca"), true))

	if err := executeConfigCmd(nil, "import-k8s", "--secret", "client"); err != nil {
		t.Fatalf("import failed: %v", err)
	}
	assertMode(t, certsDir, 0o755)
	assertMode(t, env.configCertsDir(), 0o700)
	assertMode(t, env.profileDir("client"), 0o700)
}

func TestImportK8s_HonorsConfigFlag(t *testing.T) {
	env := setupConfigCmdTest(t, "text")
	useHomeDefaultConfig(t, config.Default())
	customDir := filepath.Join(t.TempDir(), "custom")
	globalFlags.ConfigFile = filepath.Join(customDir, "dingo.yaml")
	pki := validPKI(t, "ca")
	env.kubectl.objects["secret/client"] = secretJSON(t, "client", tlsSecretData(pki, true))

	if err := executeConfigCmd(nil, "import-k8s", "--secret", "client", "--use"); err != nil {
		t.Fatalf("import failed: %v", err)
	}
	keyPath := filepath.Join(customDir, "certs", "dingo.yaml", "client", "tls.key")
	assertFileContent(t, keyPath, pki.keyPEM)
	cfg := loadTestConfig(t, globalFlags.ConfigFile)
	if p := cfg.GetProfile("client"); cfg.CurrentProfile != "client" || p == nil || p.ClientKey != keyPath {
		t.Errorf("config = %+v, want current profile client using %q", cfg, keyPath)
	}
	if err := executeConfigCmd(nil, "check"); err != nil {
		t.Errorf("check of the imported profile failed: %v", err)
	}
}

// Config files in one directory may name their profiles alike, and an import
// into one must leave the other's credentials alone.
func TestImportK8s_SameDirectoryConfigsIsolated(t *testing.T) {
	type side struct {
		file, connect, caName, secret string
		pki                           testPKI
	}
	for _, names := range [][2]string{
		{"cluster-a.yaml", "cluster-b.yaml"},
		{"config.yaml", "config.yml"},
	} {
		t.Run(names[0]+" and "+names[1], func(t *testing.T) {
			env := setupConfigCmdTest(t, "json")
			sides := []side{
				{names[0], "a.example.com:443", "ca-a", "client-a", validPKI(t, "ca-a")},
				{names[1], "b.example.com:443", "ca-b", "client-b", validPKI(t, "ca-b")},
			}
			wantProfile := func(s side) config.Profile {
				dir := filepath.Join(env.configDir, "certs", s.file, "prod")
				return config.Profile{
					Connect:    s.connect,
					TLS:        true,
					CACert:     filepath.Join(dir, "ca.crt"),
					ClientCert: filepath.Join(dir, "tls.crt"),
					ClientKey:  filepath.Join(dir, "tls.key"),
					Timeout:    30 * time.Second,
					Output:     "text",
				}
			}
			saved := map[string][]byte{}
			for _, s := range sides {
				globalFlags.ConfigFile = filepath.Join(env.configDir, s.file)
				env.kubectl.objects["secret/"+s.secret] = secretJSON(t, s.secret, tlsSecretData(s.pki, true))
				err := executeConfigCmd(nil, "import-k8s", "--secret", s.secret, "--profile", "prod", "--connect", s.connect)
				if err != nil {
					t.Fatalf("import into %s failed: %v", s.file, err)
				}
				if saved[s.file], err = os.ReadFile(globalFlags.ConfigFile); err != nil {
					t.Fatal(err)
				}
			}

			for _, s := range sides {
				globalFlags.ConfigFile = filepath.Join(env.configDir, s.file)
				assertFileContent(t, globalFlags.ConfigFile, saved[s.file])
				p := loadTestConfig(t, globalFlags.ConfigFile).GetProfile("prod")
				if p == nil {
					t.Fatalf("%s has no profile prod", s.file)
				}
				if want := wantProfile(s); *p != want {
					t.Errorf("%s profile = %+v, want %+v", s.file, *p, want)
				}
				assertFileContent(t, p.CACert, s.pki.caPEM)
				assertFileContent(t, p.ClientCert, s.pki.certPEM)
				assertFileContent(t, p.ClientKey, s.pki.keyPEM)

				env.out.Reset()
				if err := executeConfigCmd(nil, "check", "--profile", "prod"); err != nil {
					t.Fatalf("check of %s failed: %v", s.file, err)
				}
				var res configCheckResult
				if err := json.Unmarshal(env.out.Bytes(), &res); err != nil {
					t.Fatalf("decoding check output %q: %v", env.out.String(), err)
				}
				if res.Issuer != "CN="+s.caName || res.Connect != s.connect ||
					res.ClientCert != p.ClientCert || res.Status != checkStatusValid {
					t.Errorf("check of %s = %+v, want a valid certificate from %s for %s", s.file, res, s.caName, s.connect)
				}
			}
		})
	}
}

func TestImportK8s_RejectsConfigPathWithoutFileName(t *testing.T) {
	sep := string(filepath.Separator)
	for _, suffix := range []string{sep, sep + ".", sep + ".."} {
		t.Run(suffix, func(t *testing.T) {
			env := setupConfigCmdTest(t, "text")
			env.kubectl.objects["secret/client"] = secretJSON(t, "client", tlsSecretData(validPKI(t, "ca"), true))
			absent := filepath.Join(env.configDir, "absent")
			globalFlags.ConfigFile = absent + suffix

			err := executeConfigCmd(nil, "import-k8s", "--secret", "client")
			if err == nil {
				t.Fatal("expected an error")
			}
			if _, err := os.Stat(absent); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("config directory created by a refused import (stat err: %v)", err)
			}
			assertNoImport(t, env)
		})
	}
	for _, path := range []string{"", ".", "..", sep, "dir" + sep} {
		if dir, err := managedProfileDir(path, "client"); err == nil {
			t.Errorf("managedProfileDir(%q) = %q, want an error", path, dir)
		}
	}
}

// failRename makes the listed renamePath calls fail, counting from 1.
func failRename(t *testing.T, calls ...int) {
	t.Helper()
	prev := renamePath
	t.Cleanup(func() { renamePath = prev })
	n := 0
	renamePath = func(from, to string) error {
		n++
		if slices.Contains(calls, n) {
			return errors.New("injected rename failure")
		}
		return prev(from, to)
	}
}

// assertProfileFiles checks that certs/ holds only the config file's directory
// and that one only the client profile, with exactly the files in want.
func assertProfileFiles(t *testing.T, env *configCmdEnv, want map[string][]byte) {
	t.Helper()
	profileDir := env.profileDir("client")
	for dir, count := range map[string]int{
		filepath.Join(env.configDir, "certs"): 1, env.configCertsDir(): 1, profileDir: len(want),
	} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != count {
			t.Errorf("%s holds %v, want %d entries", dir, entries, count)
		}
	}
	for name, data := range want {
		assertFileContent(t, filepath.Join(profileDir, name), data)
	}
}

func plantProfile(t *testing.T, env *configCmdEnv, files map[string][]byte) string {
	t.Helper()
	profileDir := env.profileDir("client")
	if err := os.MkdirAll(profileDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(profileDir, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return profileDir
}

func TestImportK8s_FailedReplacementKeepsPreviousFiles(t *testing.T) {
	for name, failCall := range map[string]int{"setting aside the previous files": 1, "installing the new files": 2} {
		t.Run(name, func(t *testing.T) {
			env := setupConfigCmdTest(t, "text")
			first := tlsSecretData(validPKI(t, "ca"), true)
			env.kubectl.objects["secret/client"] = secretJSON(t, "client", first)
			if err := executeConfigCmd(nil, "import-k8s", "--secret", "client"); err != nil {
				t.Fatalf("first import failed: %v", err)
			}
			savedConfig, err := os.ReadFile(env.configPath)
			if err != nil {
				t.Fatal(err)
			}

			env.kubectl.objects["secret/client"] = secretJSON(t, "client", tlsSecretData(validPKI(t, "ca"), true))
			failRename(t, failCall)
			err = executeConfigCmd(nil, "import-k8s", "--secret", "client", "--connect", "new.example.com:443")
			if err == nil || !strings.Contains(err.Error(), "injected rename failure") {
				t.Fatalf("error = %v, want the injected failure", err)
			}

			assertProfileFiles(t, env, first)
			assertFileContent(t, env.configPath, savedConfig)
		})
	}
}

func TestInstallProfileFiles_FailureKeepsPreviousFiles(t *testing.T) {
	previous := map[string][]byte{"ca.crt": []byte("old ca"), "tls.crt": []byte("old cert"), "tls.key": []byte("old key")}
	newFiles := []privateFile{
		{name: "ca.crt", data: []byte("new ca")},
		{name: "tls.crt", data: []byte("new cert")},
		{name: "tls.key", data: []byte("new key")},
	}
	unwritable := append(slices.Clone(newFiles[:2]), privateFile{name: filepath.Join("absent", "tls.key")})
	tests := []struct {
		name   string
		files  []privateFile
		commit func() error
	}{
		{"writing the last file", unwritable, func() error { return nil }},
		{"saving the config", newFiles, func() error { return errors.New("config not saved") }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := setupConfigCmdTest(t, "text")
			profileDir := plantProfile(t, env, previous)

			if err := installProfileFiles(profileDir, tt.files, tt.commit); err == nil {
				t.Fatal("expected an error")
			}
			assertProfileFiles(t, env, previous)
		})
	}

	t.Run("saving the config of a new profile", func(t *testing.T) {
		env := setupConfigCmdTest(t, "text")
		profileDir := env.profileDir("client")
		err := installProfileFiles(profileDir, newFiles, func() error { return errors.New("config not saved") })
		if err == nil {
			t.Fatal("expected an error")
		}
		entries, err := os.ReadDir(filepath.Dir(profileDir))
		if err != nil || len(entries) != 0 {
			t.Errorf("certs directory holds %v (err: %v), want nothing", entries, err)
		}
	})
}

func TestInstallProfileFiles_FailedRestoreNamesTheBackup(t *testing.T) {
	env := setupConfigCmdTest(t, "text")
	profileDir := plantProfile(t, env, map[string][]byte{"tls.key": []byte("old key")})
	failRename(t, 2, 3)

	err := installProfileFiles(profileDir, []privateFile{{name: "tls.key", data: []byte("new key")}}, func() error { return nil })
	if err == nil {
		t.Fatal("expected an error")
	}
	certsDir := env.configCertsDir()
	entries, readErr := os.ReadDir(certsDir)
	if readErr != nil || len(entries) != 1 {
		t.Fatalf("certs directory holds %v (err: %v), want only the kept backup", entries, readErr)
	}
	backup := filepath.Join(certsDir, entries[0].Name(), "old")
	if !strings.Contains(err.Error(), strconv.Quote(backup)) {
		t.Errorf("error %q does not name the backup %q", err, backup)
	}
	assertFileContent(t, filepath.Join(backup, "tls.key"), []byte("old key"))
}

func TestImportK8s_ReimportKeepsOtherFiles(t *testing.T) {
	env := setupConfigCmdTest(t, "text")
	plantProfile(t, env, map[string][]byte{"tls.key": []byte("old key"), "notes.txt": []byte("mine")})
	want := tlsSecretData(validPKI(t, "ca"), true)
	env.kubectl.objects["secret/client"] = secretJSON(t, "client", want)

	if err := executeConfigCmd(nil, "import-k8s", "--secret", "client"); err != nil {
		t.Fatalf("import failed: %v", err)
	}
	want["notes.txt"] = []byte("mine")
	assertProfileFiles(t, env, want)
}

// The same name in both directories stands in for a case-insensitive
// filesystem, where looking up CA.crt finds the new ca.crt.
func TestMoveUnmanagedFiles_KeepsNamesAlreadyInDestination(t *testing.T) {
	from, to := t.TempDir(), t.TempDir()
	for path, content := range map[string]string{
		filepath.Join(from, "CA.crt"):    "old",
		filepath.Join(from, "notes.txt"): "mine",
		filepath.Join(to, "CA.crt"):      "new",
	} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := moveUnmanagedFiles(from, to, []privateFile{{name: "ca.crt"}}); err != nil {
		t.Fatal(err)
	}
	assertFileContent(t, filepath.Join(to, "CA.crt"), []byte("new"))
	assertFileContent(t, filepath.Join(to, "notes.txt"), []byte("mine"))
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
		{"server name with port", []string{"--secret", "client", "--server-name", "node.cardano.svc:3003"}},
		{"wildcard server name", []string{"--secret", "client", "--server-name", "*.cardano.svc"}},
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
			configCertsDir := filepath.Join(certsDir, "config.yaml")
			if err := os.Mkdir(configCertsDir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(outside, filepath.Join(configCertsDir, "client")); err != nil {
				t.Skipf("symlinks unavailable: %v", err)
			}
		}},
		{"config certs directory", func(t *testing.T, certsDir, outside string) {
			if err := os.Symlink(outside, filepath.Join(certsDir, "config.yaml")); err != nil {
				t.Skipf("symlinks unavailable: %v", err)
			}
		}},
		{"certs directory", func(t *testing.T, certsDir, outside string) {
			if err := os.Remove(certsDir); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(outside, certsDir); err != nil {
				t.Skipf("symlinks unavailable: %v", err)
			}
		}},
		{"key file", func(t *testing.T, certsDir, outside string) {
			profileDir := filepath.Join(certsDir, "config.yaml", "client")
			if err := os.MkdirAll(profileDir, 0o700); err != nil {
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
			if _, err := os.Lstat(filepath.Join(env.profileDir("client"), "ca.crt")); !errors.Is(err, fs.ErrNotExist) {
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
	profileDir := env.profileDir("client")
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
			for _, want := range []string{"client", "operator", "CN=cluster-ca", filepath.Join("certs", "config.yaml", "client", "tls.key")} {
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

// importWithClusterCA creates profile "client" the way a two-CA deployment
// does: the cluster CA from a ConfigMap, the client Secret from the clients CA.
func importWithClusterCA(t *testing.T, env *configCmdEnv, args ...string) testPKI {
	t.Helper()
	cluster := validPKI(t, "cluster-ca")
	env.kubectl.objects["secret/client"] = secretJSON(t, "client", tlsSecretData(validPKI(t, "clients-ca"), true))
	env.kubectl.objects["configmap/trust"] = configMapJSON(t, "trust", map[string]string{"ca.crt": string(cluster.caPEM)}, nil)
	args = append([]string{"import-k8s", "--secret", "client", "--ca-configmap", "trust"}, args...)
	if err := executeConfigCmd(nil, args...); err != nil {
		t.Fatalf("first import failed: %v", err)
	}
	return cluster
}

func TestImportK8s_ReimportKeepsManagedCA(t *testing.T) {
	for _, withCA := range []bool{true, false} {
		t.Run("Secret with ca.crt "+strconv.FormatBool(withCA), func(t *testing.T) {
			env := setupConfigCmdTest(t, "text")
			cluster := importWithClusterCA(t, env)

			renewed := validPKI(t, "clients-ca")
			env.kubectl.objects["secret/client"] = secretJSON(t, "client", tlsSecretData(renewed, withCA))
			if err := executeConfigCmd(nil, "import-k8s", "--secret", "client"); err != nil {
				t.Fatalf("re-import failed: %v", err)
			}

			assertProfileFiles(t, env, map[string][]byte{
				"ca.crt": cluster.caPEM, "tls.crt": renewed.certPEM, "tls.key": renewed.keyPEM,
			})
			want := filepath.Join(env.profileDir("client"), "ca.crt")
			assertMode(t, want, 0o600)
			if p := loadTestConfig(t, env.configPath).GetProfile("client"); p == nil || p.CACert != want {
				t.Errorf("profile = %+v, want ca_cert %q", p, want)
			}
		})
	}
}

// A CA the user put beside the imported files moves into the managed name.
func TestImportK8s_ReimportKeepsCAUnderAnotherNameInProfileDir(t *testing.T) {
	env := setupConfigCmdTest(t, "text")
	importWithClusterCA(t, env)
	mine := validPKI(t, "my-ca")
	profileDir := plantProfile(t, env, map[string][]byte{"mine.pem": mine.caPEM})
	setProfileCA(t, env, filepath.Join(profileDir, "mine.pem"))

	if err := executeConfigCmd(nil, "import-k8s", "--secret", "client"); err != nil {
		t.Fatalf("re-import failed: %v", err)
	}
	assertFileContent(t, filepath.Join(profileDir, "ca.crt"), mine.caPEM)
	assertFileContent(t, filepath.Join(profileDir, "mine.pem"), mine.caPEM)
	want := filepath.Join(profileDir, "ca.crt")
	if p := loadTestConfig(t, env.configPath).GetProfile("client"); p == nil || p.CACert != want {
		t.Errorf("profile = %+v, want ca_cert %q", p, want)
	}
}

func setProfileCA(t *testing.T, env *configCmdEnv, path string) {
	t.Helper()
	cfg := loadTestConfig(t, env.configPath)
	p := cfg.Profiles["client"]
	p.CACert = path
	cfg.SetProfile("client", p)
	if err := cfg.SaveTo(env.configPath); err != nil {
		t.Fatal(err)
	}
}

func TestImportK8s_ReimportKeepsExternalCAPath(t *testing.T) {
	env := setupConfigCmdTest(t, "json")
	cluster := validPKI(t, "cluster-ca")
	external := filepath.Join(t.TempDir(), "cluster.pem")
	if err := os.WriteFile(external, cluster.caPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.SetProfile("client", config.Profile{Connect: "node.example.com:443", TLS: true, CACert: external})
	if err := cfg.SaveTo(env.configPath); err != nil {
		t.Fatal(err)
	}
	pki := validPKI(t, "clients-ca")
	env.kubectl.objects["secret/client"] = secretJSON(t, "client", tlsSecretData(pki, true))

	if err := executeConfigCmd(nil, "import-k8s", "--secret", "client"); err != nil {
		t.Fatalf("import failed: %v", err)
	}
	assertProfileFiles(t, env, map[string][]byte{"tls.crt": pki.certPEM, "tls.key": pki.keyPEM})
	assertFileContent(t, external, cluster.caPEM)
	if p := loadTestConfig(t, env.configPath).GetProfile("client"); p == nil || p.CACert != external {
		t.Errorf("profile = %+v, want ca_cert %q", p, external)
	}
	var res importK8sResult
	if err := json.Unmarshal(env.out.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if res.CACert != external {
		t.Errorf("reported ca_cert = %q, want %q", res.CACert, external)
	}
}

func TestImportK8s_CopiedConfigDecouplesManagedCA(t *testing.T) {
	env := setupConfigCmdTest(t, "text")
	clusterA := importWithClusterCA(t, env)

	configB := filepath.Join(env.configDir, "cluster-b.yaml")
	rawA, err := os.ReadFile(env.configPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configB, rawA, 0o600); err != nil {
		t.Fatal(err)
	}

	// Importing into the copied config without --ca-* must copy the kept CA
	// into cluster-b.yaml's own directory so a later CA change on config.yaml
	// cannot alter cluster-b.yaml's trust bundle.
	globalFlags.ConfigFile = configB
	renewedB := validPKI(t, "clients-b")
	env.kubectl.objects["secret/client"] = secretJSON(t, "client", tlsSecretData(renewedB, true))
	if err := executeConfigCmd(nil, "import-k8s", "--secret", "client"); err != nil {
		t.Fatalf("import into copied config failed: %v", err)
	}

	globalFlags.ConfigFile = ""
	clusterA2 := validPKI(t, "cluster-ca-2")
	env.kubectl.objects["configmap/trust-2"] = configMapJSON(t, "trust-2", map[string]string{"ca.crt": string(clusterA2.caPEM)}, nil)
	if err := executeConfigCmd(nil, "import-k8s", "--secret", "client", "--ca-configmap", "trust-2"); err != nil {
		t.Fatalf("CA replacement on original config failed: %v", err)
	}

	wantCA := filepath.Join(env.configDir, "certs", "cluster-b.yaml", "client", "ca.crt")
	if p := loadTestConfig(t, configB).GetProfile("client"); p == nil || p.CACert != wantCA {
		t.Fatalf("copied config profile = %+v, want ca_cert %q", p, wantCA)
	}
	assertFileContent(t, wantCA, clusterA.caPEM)
}

func TestIsUnderDir_RelativeAndSymlinkPaths(t *testing.T) {
	base := t.TempDir()
	certs := filepath.Join(base, "certs")
	prof := filepath.Join(certs, "config.yaml", "client")
	if err := os.MkdirAll(prof, 0o700); err != nil {
		t.Fatal(err)
	}
	outsideFile := filepath.Join(base, "external.pem")
	insideFile := filepath.Join(prof, "ca.crt")

	t.Chdir(filepath.Join(certs, "config.yaml"))
	if !isUnderDir(filepath.Join("client", "ca.crt"), certs) {
		t.Error("relative path inside certs reported as outside")
	}
	t.Chdir(certs)
	if isUnderDir(filepath.Join("..", "external.pem"), certs) {
		t.Error("relative ../external.pem reported as inside certs")
	}
	if !isUnderDir(insideFile, certs) || isUnderDir(outsideFile, certs) {
		t.Error("absolute path classification wrong")
	}
	link := filepath.Join(base, "prof-link")
	if err := os.Symlink(prof, link); err == nil {
		if !isUnderDir(filepath.Join(link, "ca.crt"), certs) {
			t.Error("symlink into certs reported as outside")
		}
	}
}

func TestImportK8s_ReimportReplacesCA(t *testing.T) {
	requested := validPKI(t, "requested-ca")
	caFile := filepath.Join(t.TempDir(), "requested.pem")
	if err := os.WriteFile(caFile, requested.caPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	clients := validPKI(t, "clients-ca")
	tests := []struct {
		name string
		args []string
		// spoil, when set, makes the profile's CA bundle unusable first.
		spoil func(t *testing.T, env *configCmdEnv, caPath string)
		want  []byte
	}{
		{name: "ca-file", args: []string{"--ca-file", caFile}, want: requested.caPEM},
		{name: "ca-secret", args: []string{"--ca-secret", "new-ca"}, want: requested.caPEM},
		{name: "ca-configmap", args: []string{"--ca-configmap", "new-trust"}, want: requested.caPEM},
		{name: "ca-key names the Secret's own CA", args: []string{"--ca-key", "ca.crt"}, want: clients.caPEM},
		{name: "existing bundle is missing", spoil: func(t *testing.T, _ *configCmdEnv, caPath string) {
			if err := os.Remove(caPath); err != nil {
				t.Fatal(err)
			}
		}, want: clients.caPEM},
		{name: "existing bundle holds no certificate", spoil: func(t *testing.T, _ *configCmdEnv, caPath string) {
			if err := os.WriteFile(caPath, []byte("junk"), 0o600); err != nil {
				t.Fatal(err)
			}
		}, want: clients.caPEM},
		{name: "profile names no bundle", spoil: func(t *testing.T, env *configCmdEnv, _ string) {
			setProfileCA(t, env, "")
		}, want: clients.caPEM},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := setupConfigCmdTest(t, "text")
			importWithClusterCA(t, env)
			caPath := filepath.Join(env.profileDir("client"), "ca.crt")
			if tt.spoil != nil {
				tt.spoil(t, env, caPath)
			}
			env.kubectl.objects["secret/client"] = secretJSON(t, "client", tlsSecretData(clients, true))
			env.kubectl.objects["secret/new-ca"] = secretJSON(t, "new-ca", map[string][]byte{"ca.crt": requested.caPEM})
			env.kubectl.objects["configmap/new-trust"] = configMapJSON(t, "new-trust", map[string]string{"ca.crt": string(requested.caPEM)}, nil)

			if err := executeConfigCmd(nil, append([]string{"import-k8s", "--secret", "client"}, tt.args...)...); err != nil {
				t.Fatalf("re-import failed: %v", err)
			}
			assertFileContent(t, caPath, tt.want)
			if p := loadTestConfig(t, env.configPath).GetProfile("client"); p == nil || p.CACert != caPath {
				t.Errorf("profile = %+v, want ca_cert %q", p, caPath)
			}
		})
	}
}

func TestImportK8s_ServerName(t *testing.T) {
	env := setupConfigCmdTest(t, "text")
	importWithClusterCA(t, env, "--connect", "127.0.0.1:3003", "--server-name", "dingo-node.cardano.svc")
	if out := env.out.String(); !strings.Contains(out, "Server name: dingo-node.cardano.svc") {
		t.Errorf("output %q does not report the server name", out)
	}
	steps := []struct {
		name string
		args []string
		want string
	}{
		{"kept without the flag", nil, "dingo-node.cardano.svc"},
		{"replaced", []string{"--server-name", "10.0.0.7"}, "10.0.0.7"},
		{"cleared", []string{"--server-name", ""}, ""},
	}
	for _, step := range steps {
		if err := executeConfigCmd(nil, append([]string{"import-k8s", "--secret", "client"}, step.args...)...); err != nil {
			t.Fatalf("%s: import failed: %v", step.name, err)
		}
		p := loadTestConfig(t, env.configPath).GetProfile("client")
		if p == nil || p.ServerName != step.want || p.Connect != "127.0.0.1:3003" {
			t.Errorf("%s: profile = %+v, want server_name %q", step.name, p, step.want)
		}
	}
}

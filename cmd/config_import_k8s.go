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
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/blinklabs-io/dingoctl/internal/config"
	"github.com/spf13/cobra"
	"go.yaml.in/yaml/v3"
)

const (
	secretCertKey      = "tls.crt"
	secretKeyKey       = "tls.key"
	defaultCAKey       = "ca.crt"
	defaultImportAddr  = "localhost:8080"
	maxK8sNameLength   = 253
	maxK8sLabelLength  = 63
	certsDirName       = "certs"
	importedCAFile     = "ca.crt"
	importedCertFile   = "tls.crt"
	importedKeyFile    = "tls.key"
	defaultProfileTime = 30 * time.Second
)

// kubectlRunner runs kubectl with args and returns its stdout.
type kubectlRunner func(ctx context.Context, args []string) ([]byte, error)

// runKubectl is replaced in tests so every kubectl path runs without a
// cluster.
var runKubectl kubectlRunner = execKubectl

func execKubectl(ctx context.Context, args []string) ([]byte, error) {
	var stderr bytes.Buffer
	//nolint:gosec // argv comes from validated operator flags and no shell is involved
	c := exec.CommandContext(ctx, "kubectl", args...)
	c.Stderr = &stderr
	out, err := c.Output()
	if err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return nil, fmt.Errorf("kubectl %s: %w: %s", strings.Join(args, " "), err, msg)
		}
		return nil, fmt.Errorf("kubectl %s: %w", strings.Join(args, " "), err)
	}
	return out, nil
}

var (
	k8sSubdomainRe = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`)
	k8sLabelRe     = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)
	k8sDataKeyRe   = regexp.MustCompile(`^[-._a-zA-Z0-9]+$`)
)

type importK8sOptions struct {
	secret      string
	fromFile    string
	namespace   string
	kubeContext string
	kubeconfig  string
	caSecret    string
	caConfigMap string
	caFile      string
	caKey       string
	profile     string
	connect     string
	use         bool
}

// k8sObject holds the fields of a Secret or ConfigMap that import reads.
type k8sObject struct {
	Kind     string `json:"kind" yaml:"kind"`
	Metadata struct {
		Name string `json:"name" yaml:"name"`
	} `json:"metadata" yaml:"metadata"`
	Data       map[string]string `json:"data" yaml:"data"`
	StringData map[string]string `json:"stringData" yaml:"stringData"`
	BinaryData map[string]string `json:"binaryData" yaml:"binaryData"`
}

// newConfigImportK8sCmd creates the 'config import-k8s' subcommand.
func newConfigImportK8sCmd() *cobra.Command {
	var opts importK8sOptions

	cmd := &cobra.Command{
		Use:   "import-k8s",
		Short: "Import an mTLS profile from a Kubernetes TLS Secret",
		Long: `Import an mTLS profile from a Kubernetes TLS Secret.

The Secret must hold tls.crt and tls.key. The server CA bundle is taken from
--ca-file, --ca-secret or --ca-configmap when given, otherwise from the
Secret's own ca.crt (see --ca-key). The Secret is read with kubectl, or from
a YAML or JSON manifest with --from-file.

The certificate, key and CA bundle are validated, then written with mode 0600
to <config-dir>/certs/<profile>/, and the profile is updated to use them.

Profile names may contain only lowercase letters, digits, '-' and '_'. A
Secret name containing '.' therefore needs an explicit --profile.

Examples:
  dingoctl config import-k8s --secret dingoctl-client -n dingo --connect bark.example.com:443
  dingoctl config import-k8s --secret dingoctl-client --ca-configmap cluster-ca-bundle --use
  kubectl get secret dingoctl-client -o yaml | dingoctl config import-k8s --from-file - --profile mainnet`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runConfigImportK8s(cmd, opts)
		},
	}

	f := cmd.Flags()
	f.StringVar(&opts.secret, "secret", "", "name of the Kubernetes TLS Secret holding tls.crt and tls.key")
	f.StringVar(&opts.fromFile, "from-file", "", "read the Secret from a YAML or JSON manifest file ('-' for stdin) instead of kubectl")
	f.StringVarP(&opts.namespace, "namespace", "n", "", "Kubernetes namespace (default: kubectl's current namespace)")
	f.StringVar(&opts.kubeContext, "context", "", "kubeconfig context (default: kubectl's current context)")
	f.StringVar(&opts.kubeconfig, "kubeconfig", "", "path to the kubeconfig file")
	f.StringVar(&opts.caSecret, "ca-secret", "", "Secret holding the server CA bundle, when separate from --secret")
	f.StringVar(&opts.caConfigMap, "ca-configmap", "", "ConfigMap holding the server CA bundle, such as a trust bundle")
	f.StringVar(&opts.caFile, "ca-file", "", "local PEM file holding the server CA bundle")
	f.StringVar(&opts.caKey, "ca-key", defaultCAKey, "data key of the CA bundle in the Secret or ConfigMap")
	f.StringVar(&opts.profile, "profile", "", "profile to create or update (default: the Secret name)")
	f.StringVar(&opts.connect, "connect", "", "Bark endpoint host:port (default: keep the profile's, or "+defaultImportAddr+" for a new profile)")
	f.BoolVar(&opts.use, "use", false, "make the imported profile the current profile")

	cmd.MarkFlagsMutuallyExclusive("secret", "from-file")
	cmd.MarkFlagsOneRequired("secret", "from-file")
	cmd.MarkFlagsMutuallyExclusive("ca-secret", "ca-configmap", "ca-file")

	return cmd
}

func runConfigImportK8s(cmd *cobra.Command, opts importK8sOptions) error {
	if err := validateImportFlags(cmd, opts); err != nil {
		return err
	}

	cfg, err := config.Load()
	if err != nil {
		return err
	}

	secret, err := loadSecret(cmd, opts)
	if err != nil {
		return err
	}

	profileName := opts.profile
	if !cmd.Flags().Changed("profile") {
		switch {
		case opts.secret != "":
			profileName = opts.secret
		case secret.Metadata.Name != "":
			profileName = secret.Metadata.Name
		default:
			profileName = "default"
		}
	}
	if err := validateProfileName(profileName); err != nil {
		return err
	}

	certPEM, err := requiredSecretValue(secret, secretCertKey)
	if err != nil {
		return err
	}
	keyPEM, err := requiredSecretValue(secret, secretKeyKey)
	if err != nil {
		return err
	}
	caPEM, err := resolveCABundle(cmd.Context(), opts, secret)
	if err != nil {
		return err
	}

	leaf, err := validateImportedPEM(certPEM, keyPEM, caPEM)
	if err != nil {
		return err
	}

	configDir, err := filepath.Abs(config.GetConfigDir())
	if err != nil {
		return fmt.Errorf("resolving config directory: %w", err)
	}
	profileDir := filepath.Join(configDir, certsDirName, profileName)
	caPath := filepath.Join(profileDir, importedCAFile)
	certPath := filepath.Join(profileDir, importedCertFile)
	keyPath := filepath.Join(profileDir, importedKeyFile)

	if err := writePrivateFiles(configDir, profileDir, []privateFile{
		{path: caPath, data: caPEM},
		{path: certPath, data: certPEM},
		{path: keyPath, data: keyPEM},
	}); err != nil {
		return err
	}

	profile := config.Profile{
		Connect: defaultImportAddr,
		Timeout: defaultProfileTime,
		Output:  "text",
	}
	if existing, ok := cfg.Profiles[profileName]; ok {
		profile = existing
	}
	if opts.connect != "" {
		profile.Connect = opts.connect
	}
	profile.TLS = true
	profile.Insecure = false
	profile.CACert = caPath
	profile.ClientCert = certPath
	profile.ClientKey = keyPath

	cfg.SetProfile(profileName, profile)
	if opts.use {
		cfg.CurrentProfile = profileName
	}
	if err := cfg.Save(); err != nil {
		return err
	}

	return GetOutputPrinter().Print(importK8sResult{
		Profile:    profileName,
		Connect:    profile.Connect,
		Current:    cfg.CurrentProfile == profileName,
		SubjectCN:  leaf.Subject.CommonName,
		Issuer:     leaf.Issuer.String(),
		NotAfter:   leaf.NotAfter.UTC(),
		CACert:     caPath,
		ClientCert: certPath,
		ClientKey:  keyPath,
	})
}

func validateImportFlags(cmd *cobra.Command, opts importK8sOptions) error {
	names := []struct{ flag, value string }{
		{"secret", opts.secret},
		{"ca-secret", opts.caSecret},
		{"ca-configmap", opts.caConfigMap},
	}
	for _, n := range names {
		if cmd.Flags().Changed(n.flag) && !isK8sSubdomain(n.value) {
			return fmt.Errorf("invalid --%s %q: not a valid Kubernetes object name", n.flag, n.value)
		}
	}
	if opts.namespace != "" &&
		(len(opts.namespace) > maxK8sLabelLength || !k8sLabelRe.MatchString(opts.namespace)) {
		return fmt.Errorf("invalid --namespace %q: not a valid Kubernetes namespace", opts.namespace)
	}
	if len(opts.caKey) > maxK8sNameLength || !k8sDataKeyRe.MatchString(opts.caKey) {
		return fmt.Errorf("invalid --ca-key %q: not a valid Secret or ConfigMap data key", opts.caKey)
	}
	if cmd.Flags().Changed("from-file") && opts.fromFile == "" {
		return errors.New("--from-file needs a path, or '-' for stdin")
	}
	if cmd.Flags().Changed("ca-file") && opts.caFile == "" {
		return errors.New("--ca-file needs a path")
	}
	if opts.connect != "" {
		if _, _, err := net.SplitHostPort(opts.connect); err != nil {
			return fmt.Errorf("invalid --connect %q: %w", opts.connect, err)
		}
	}
	return nil
}

func isK8sSubdomain(name string) bool {
	return len(name) <= maxK8sNameLength && k8sSubdomainRe.MatchString(name)
}

// validateProfileName confines a profile name to characters that survive a
// config round-trip and form a single path segment. The config loader splits
// keys on '.' and lowercases them, so "a.b" or "Prod" would save a config
// that no longer loads; the same set also rules out "..", separators and NUL
// in the certs/<profile> directory.
func validateProfileName(name string) error {
	if name == "" {
		return errors.New("profile name must not be empty")
	}
	for _, r := range name {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' && r != '_' {
			return fmt.Errorf(
				"invalid profile name %q: use only lowercase letters, digits, '-' and '_'; pass --profile to choose a valid name",
				name,
			)
		}
	}
	return nil
}

func kubectlGetArgs(opts importK8sOptions, kind, name string) []string {
	// The single-argument --flag=value form keeps a value that begins with
	// '-' from being parsed by kubectl as a separate flag.
	var args []string
	if opts.kubeContext != "" {
		args = append(args, "--context="+opts.kubeContext)
	}
	if opts.kubeconfig != "" {
		args = append(args, "--kubeconfig="+opts.kubeconfig)
	}
	if opts.namespace != "" {
		args = append(args, "--namespace="+opts.namespace)
	}
	return append(args, "get", kind, name, "--output=json")
}

func fetchK8sObject(ctx context.Context, opts importK8sOptions, kind, name, wantKind string) (*k8sObject, error) {
	out, err := runKubectl(ctx, kubectlGetArgs(opts, kind, name))
	if err != nil {
		return nil, err
	}
	obj, err := parseK8sObject(out, wantKind)
	if err != nil {
		return nil, fmt.Errorf("%s %q: %w", kind, name, err)
	}
	return obj, nil
}

func loadSecret(cmd *cobra.Command, opts importK8sOptions) (*k8sObject, error) {
	if opts.secret != "" {
		return fetchK8sObject(cmd.Context(), opts, "secret", opts.secret, "Secret")
	}
	var data []byte
	var err error
	if opts.fromFile == "-" {
		data, err = io.ReadAll(cmd.InOrStdin())
	} else {
		data, err = os.ReadFile(opts.fromFile)
	}
	if err != nil {
		return nil, fmt.Errorf("reading secret manifest %q: %w", opts.fromFile, err)
	}
	obj, err := parseK8sObject(data, "Secret")
	if err != nil {
		return nil, fmt.Errorf("secret manifest %q: %w", opts.fromFile, err)
	}
	return obj, nil
}

// parseK8sObject decodes a JSON or YAML manifest. JSON goes through
// encoding/json because JSON indented with tabs is not valid YAML.
func parseK8sObject(data []byte, wantKind string) (*k8sObject, error) {
	var obj k8sObject
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil, errors.New("manifest is empty")
	}
	// Decode the untrimmed bytes: trimming would drop the final line break
	// of a block scalar that ends the manifest, altering the PEM it holds.
	var err error
	if trimmed[0] == '{' {
		err = json.Unmarshal(data, &obj)
	} else {
		err = yaml.Unmarshal(data, &obj)
	}
	if err != nil {
		return nil, fmt.Errorf("decoding manifest: %w", err)
	}
	if obj.Kind != "" && obj.Kind != wantKind {
		return nil, fmt.Errorf("manifest kind is %q, want %q", obj.Kind, wantKind)
	}
	return &obj, nil
}

// secretValue looks key up in stringData before data, because the API
// server merges stringData over data when both carry the same key.
func secretValue(obj *k8sObject, key string) ([]byte, bool, error) {
	if v, ok := obj.StringData[key]; ok {
		return []byte(v), true, nil
	}
	if v, ok := obj.Data[key]; ok {
		b, err := base64.StdEncoding.DecodeString(v)
		if err != nil {
			return nil, true, fmt.Errorf("decoding data[%q]: %w", key, err)
		}
		return b, true, nil
	}
	return nil, false, nil
}

func configMapValue(obj *k8sObject, key string) ([]byte, bool, error) {
	if v, ok := obj.Data[key]; ok {
		return []byte(v), true, nil
	}
	if v, ok := obj.BinaryData[key]; ok {
		b, err := base64.StdEncoding.DecodeString(v)
		if err != nil {
			return nil, true, fmt.Errorf("decoding binaryData[%q]: %w", key, err)
		}
		return b, true, nil
	}
	return nil, false, nil
}

func requiredSecretValue(obj *k8sObject, key string) ([]byte, error) {
	v, ok, err := secretValue(obj, key)
	if err != nil {
		return nil, fmt.Errorf("secret %q: %w", obj.Metadata.Name, err)
	}
	if !ok || len(v) == 0 {
		return nil, fmt.Errorf("secret %q has no %q", obj.Metadata.Name, key)
	}
	return v, nil
}

func resolveCABundle(ctx context.Context, opts importK8sOptions, secret *k8sObject) ([]byte, error) {
	switch {
	case opts.caFile != "":
		data, err := os.ReadFile(opts.caFile)
		if err != nil {
			return nil, fmt.Errorf("reading --ca-file: %w", err)
		}
		return data, nil
	case opts.caSecret != "":
		obj, err := fetchK8sObject(ctx, opts, "secret", opts.caSecret, "Secret")
		if err != nil {
			return nil, err
		}
		v, ok, err := secretValue(obj, opts.caKey)
		if err != nil {
			return nil, fmt.Errorf("secret %q: %w", opts.caSecret, err)
		}
		if !ok || len(v) == 0 {
			return nil, fmt.Errorf("secret %q has no %q; set --ca-key to the key holding the CA bundle", opts.caSecret, opts.caKey)
		}
		return v, nil
	case opts.caConfigMap != "":
		obj, err := fetchK8sObject(ctx, opts, "configmap", opts.caConfigMap, "ConfigMap")
		if err != nil {
			return nil, err
		}
		v, ok, err := configMapValue(obj, opts.caKey)
		if err != nil {
			return nil, fmt.Errorf("configmap %q: %w", opts.caConfigMap, err)
		}
		if !ok || len(v) == 0 {
			return nil, fmt.Errorf("configmap %q has no %q; set --ca-key to the key holding the CA bundle", opts.caConfigMap, opts.caKey)
		}
		return v, nil
	default:
		v, ok, err := secretValue(secret, opts.caKey)
		if err != nil {
			return nil, fmt.Errorf("secret %q: %w", secret.Metadata.Name, err)
		}
		if !ok || len(v) == 0 {
			return nil, fmt.Errorf(
				"secret %q has no %q; pass --ca-configmap, --ca-secret or --ca-file to supply the server CA bundle",
				secret.Metadata.Name, opts.caKey,
			)
		}
		return v, nil
	}
}

// validateImportedPEM checks everything that would make the profile unusable
// before any file is written, and returns the client leaf certificate.
func validateImportedPEM(certPEM, keyPEM, caPEM []byte) (*x509.Certificate, error) {
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, fmt.Errorf("invalid client keypair (%s, %s): %w", secretCertKey, secretKeyKey, err)
	}
	if err := checkCompletePEM(secretCertKey, certPEM); err != nil {
		return nil, err
	}
	if err := checkCompletePEM(secretKeyKey, keyPEM); err != nil {
		return nil, err
	}
	leaf := pair.Leaf
	if leaf == nil {
		leaf, err = x509.ParseCertificate(pair.Certificate[0])
		if err != nil {
			return nil, fmt.Errorf("parsing client certificate: %w", err)
		}
	}
	now := time.Now()
	if now.After(leaf.NotAfter) {
		return nil, fmt.Errorf(
			"client certificate expired at %s; renew it before importing",
			leaf.NotAfter.UTC().Format(time.RFC3339),
		)
	}
	if now.Before(leaf.NotBefore) {
		return nil, fmt.Errorf(
			"client certificate is not valid until %s; check the system clock or the certificate",
			leaf.NotBefore.UTC().Format(time.RFC3339),
		)
	}
	if err := validateCABundle(caPEM); err != nil {
		return nil, err
	}
	return leaf, nil
}

func checkCompletePEM(name string, pemBytes []byte) error {
	for rest := pemBytes; ; {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			if len(bytes.TrimSpace(rest)) > 0 {
				return fmt.Errorf("%s contains trailing or truncated PEM data", name)
			}
			return nil
		}
	}
}

// validateCABundle is stricter than x509.CertPool.AppendCertsFromPEM, which
// skips blocks it cannot parse: a bundle with a corrupt certificate or a
// stray private key is rejected rather than written next to the profile.
func validateCABundle(caPEM []byte) error {
	count := 0
	rest := caPEM
	for {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			if count > 0 && len(bytes.TrimSpace(rest)) > 0 {
				return errors.New("CA bundle contains trailing or truncated PEM data")
			}
			break
		}
		if block.Type != "CERTIFICATE" {
			return fmt.Errorf("CA bundle contains a %q PEM block; only certificates are allowed", block.Type)
		}
		if _, err := x509.ParseCertificate(block.Bytes); err != nil {
			return fmt.Errorf("CA bundle certificate %d: %w", count+1, err)
		}
		count++
	}
	if count == 0 {
		return errors.New("CA bundle contains no PEM certificates")
	}
	return nil
}

type privateFile struct {
	path string
	data []byte
}

// writePrivateFiles creates <configDir>/certs and profileDir owner-only and
// replaces each file atomically. A symlinked directory or file is refused so
// the key cannot be written outside the config directory.
func writePrivateFiles(configDir, profileDir string, files []privateFile) error {
	if err := os.MkdirAll(configDir, 0o750); err != nil {
		return fmt.Errorf("creating config directory: %w", err)
	}
	for _, dir := range []string{filepath.Dir(profileDir), profileDir} {
		if err := ensurePrivateDir(dir); err != nil {
			return err
		}
	}
	// Check every target before replacing any, so a refused file does not
	// leave the profile with a mix of old and new material.
	for _, f := range files {
		if err := checkReplaceable(f.path); err != nil {
			return err
		}
	}
	for _, f := range files {
		if err := writeFileAtomic(f.path, f.data); err != nil {
			return err
		}
	}
	return nil
}

func ensurePrivateDir(dir string) error {
	fi, err := os.Lstat(dir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		if err := os.Mkdir(dir, 0o700); err != nil {
			return fmt.Errorf("creating %q: %w", dir, err)
		}
	case err != nil:
		return fmt.Errorf("checking %q: %w", dir, err)
	case fi.Mode()&fs.ModeSymlink != 0 || !fi.IsDir():
		return fmt.Errorf("refusing to use %q: not a directory (symlinks are not followed)", dir)
	}
	// Mkdir is subject to the umask and an existing directory keeps its
	// mode, so tighten it explicitly.
	if err := os.Chmod(dir, 0o700); err != nil {
		return fmt.Errorf("restricting %q: %w", dir, err)
	}
	return nil
}

func checkReplaceable(path string) error {
	fi, err := os.Lstat(path)
	switch {
	case err == nil && !fi.Mode().IsRegular():
		return fmt.Errorf("refusing to overwrite %q: not a regular file (symlinks are not followed)", path)
	case err != nil && !errors.Is(err, fs.ErrNotExist):
		return fmt.Errorf("checking %q: %w", path, err)
	}
	return nil
}

func writeFileAtomic(path string, data []byte) (err error) {
	if err = checkReplaceable(path); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("creating temporary file for %q: %w", path, err)
	}
	tmpName := tmp.Name()
	defer func() {
		if err != nil {
			_ = tmp.Close()
			_ = os.Remove(tmpName)
		}
	}()
	if _, err = tmp.Write(data); err != nil {
		return fmt.Errorf("writing %q: %w", path, err)
	}
	if err = tmp.Sync(); err != nil {
		return fmt.Errorf("syncing %q: %w", path, err)
	}
	if err = tmp.Close(); err != nil {
		return fmt.Errorf("closing %q: %w", path, err)
	}
	if err = os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("replacing %q: %w", path, err)
	}
	return nil
}

type importK8sResult struct {
	Profile    string    `json:"profile" yaml:"profile"`
	Connect    string    `json:"connect" yaml:"connect"`
	Current    bool      `json:"current" yaml:"current"`
	SubjectCN  string    `json:"subject_cn" yaml:"subject_cn"`
	Issuer     string    `json:"issuer" yaml:"issuer"`
	NotAfter   time.Time `json:"not_after" yaml:"not_after"`
	CACert     string    `json:"ca_cert" yaml:"ca_cert"`
	ClientCert string    `json:"client_cert" yaml:"client_cert"`
	ClientKey  string    `json:"client_key" yaml:"client_key"`
}

func (r importK8sResult) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "Imported profile %q", r.Profile)
	if r.Current {
		b.WriteString(" (current)")
	}
	fmt.Fprintf(&b, "\nConnect: %s", r.Connect)
	fmt.Fprintf(&b, "\nSubject CN: %s", r.SubjectCN)
	fmt.Fprintf(&b, "\nIssuer: %s", r.Issuer)
	fmt.Fprintf(&b, "\nNot after: %s", r.NotAfter.Format(time.RFC3339))
	fmt.Fprintf(&b, "\nCA cert: %s", r.CACert)
	fmt.Fprintf(&b, "\nClient cert: %s", r.ClientCert)
	fmt.Fprintf(&b, "\nClient key: %s", r.ClientKey)
	return b.String()
}

func (r importK8sResult) TableHeader() []string {
	return []string{"profile", "connect", "current", "subject_cn", "issuer", "not_after", "ca_cert", "client_cert", "client_key"}
}

func (r importK8sResult) TableRows() [][]string {
	current := ""
	if r.Current {
		current = "*"
	}
	return [][]string{{
		r.Profile, r.Connect, current, r.SubjectCN, r.Issuer,
		r.NotAfter.Format(time.RFC3339), r.CACert, r.ClientCert, r.ClientKey,
	}}
}

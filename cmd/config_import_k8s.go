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
	"slices"
	"strings"
	"time"

	"github.com/blinklabs-io/dingoctl/internal/client"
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
	// #nosec G204 -- fixed binary, no shell; object names are validated and other values are single --flag=value arguments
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
	serverName  string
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
--ca-file, --ca-secret or --ca-configmap when given. Otherwise an existing
profile keeps the CA bundle it has, because the Secret's own ca.crt is the CA
that issued the client certificate, which need not be the one that issued the
server's. A profile without a usable CA bundle takes the Secret's ca.crt. Pass
--ca-key to take the bundle from that key of the Secret regardless. The Secret
is read with kubectl, or from a YAML or JSON manifest with --from-file.

--server-name sets the name the server certificate is verified against. It is
needed when dialing an address the certificate does not list, such as
127.0.0.1 through kubectl port-forward. An existing profile keeps its server
name unless the flag is given; an empty value clears it.

The certificate, key and CA bundle are validated, then written with mode 0600
to certs/<config-file>/<profile>/ next to the config file (see --config), such
as certs/config.yaml/mainnet/, and the profile is updated to use them. Comments
and other text around the PEM blocks are kept, but a malformed or truncated
block, or one with PEM headers, is rejected. If the import fails, the profile's
previous files are kept.

Profile names may contain only lowercase letters, digits, '-' and '_'. A
Secret name containing '.' therefore needs an explicit --profile.

Examples:
  dingoctl config import-k8s --secret dingoctl-client -n dingo --connect bark.example.com:443
  dingoctl config import-k8s --secret dingoctl-client --ca-configmap cluster-ca-bundle --use
  dingoctl config import-k8s --secret dingoctl-client --connect 127.0.0.1:3003 --server-name dingo-node.cardano.svc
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
	f.StringVar(&opts.serverName, "server-name", "", "name to verify the server certificate against (default: keep the profile's, or the --connect host)")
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

	configPath := selectedConfigPath()
	cfg, err := config.LoadFrom(configPath)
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
	leaf, err := validateClientPEM(certPEM, keyPEM)
	if err != nil {
		return err
	}

	profileDir, err := managedProfileDir(configPath, profileName)
	if err != nil {
		return err
	}
	caPath := filepath.Join(profileDir, importedCAFile)
	certPath := filepath.Join(profileDir, importedCertFile)
	keyPath := filepath.Join(profileDir, importedKeyFile)

	profile := config.Profile{
		Connect: defaultImportAddr,
		Timeout: defaultProfileTime,
		Output:  "text",
	}
	if existing, ok := cfg.Profiles[profileName]; ok {
		profile = existing
	}

	files := []privateFile{
		{name: importedCertFile, data: certPEM},
		{name: importedKeyFile, data: keyPEM},
	}
	certsRoot := filepath.Dir(filepath.Dir(profileDir))
	var caPEM []byte
	if !caSourceRequested(cmd) {
		caPEM = readUsableCABundle(profile.CACert)
	}
	if caPEM != nil && !isUnderDir(profile.CACert, certsRoot) {
		caPath = profile.CACert
	} else {
		if caPEM == nil {
			caPEM, err = resolveCABundle(cmd.Context(), opts, secret)
			if err != nil {
				return err
			}
			if err := validateCABundle(caPEM); err != nil {
				return err
			}
		}
		files = append(files, privateFile{name: importedCAFile, data: caPEM})
	}

	if opts.connect != "" {
		profile.Connect = opts.connect
	}
	if cmd.Flags().Changed("server-name") {
		profile.ServerName = opts.serverName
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
	err = installProfileFiles(profileDir, files, func() error { return cfg.SaveTo(configPath) })
	if err != nil {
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
		ServerName: profile.ServerName,
		ClientCert: certPath,
		ClientKey:  keyPath,
	})
}

// managedProfileDir returns the directory import writes a profile's files to:
// certs/<config-file>/<profile> next to the config file. The whole file name,
// extension included, is part of the path because config files in one directory
// may hold profiles of the same name.
func managedProfileDir(configPath, profileName string) (string, error) {
	if configPath == "" ||
		slices.Contains([]string{".", "..", string(filepath.Separator)}, filepath.Base(configPath)) ||
		os.IsPathSeparator(configPath[len(configPath)-1]) {
		return "", fmt.Errorf("config path %q does not name a file", configPath)
	}
	absConfigPath, err := filepath.Abs(configPath)
	if err != nil {
		return "", fmt.Errorf("resolving config path: %w", err)
	}
	configDir, configBase := filepath.Dir(absConfigPath), filepath.Base(absConfigPath)
	if absConfigPath == configDir || slices.Contains([]string{".", ".."}, configBase) {
		return "", fmt.Errorf("config path %q does not name a file", configPath)
	}
	return filepath.Join(configDir, certsDirName, configBase, profileName), nil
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
	if opts.serverName != "" && net.ParseIP(opts.serverName) == nil &&
		!isK8sSubdomain(strings.ToLower(opts.serverName)) {
		return fmt.Errorf("invalid --server-name %q: want a DNS name or IP address without a port", opts.serverName)
	}
	return nil
}

// caSourceRequested reports whether the caller chose where the CA bundle comes
// from. --ca-key alone chooses that key of the client Secret.
func caSourceRequested(cmd *cobra.Command) bool {
	return slices.ContainsFunc(
		[]string{"ca-file", "ca-secret", "ca-configmap", "ca-key"},
		cmd.Flags().Changed,
	)
}

// readUsableCABundle returns the content of the CA bundle at path, or nil when
// a connection could not use it. It accepts what connecting accepts, which is
// less strict than validateCABundle: a bundle that works must not be replaced.
func readUsableCABundle(path string) []byte {
	if path == "" {
		return nil
	}
	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil || !x509.NewCertPool().AppendCertsFromPEM(data) {
		return nil
	}
	return data
}

// isUnderDir reports whether path lies inside root (at any depth). It resolves
// relative paths and symlinks on the parent directory and compares directory
// inodes so alternate spellings or casing match the filesystem.
func isUnderDir(path, root string) bool {
	if path == "" {
		return false
	}
	want, err := os.Stat(root)
	if err != nil {
		return false
	}
	absPath, err := filepath.Abs(path)
	if err != nil {
		return false
	}
	cur, err := filepath.EvalSymlinks(filepath.Dir(absPath))
	if err != nil {
		cur = filepath.Dir(absPath)
	}
	for {
		info, err := os.Stat(cur)
		if err == nil && os.SameFile(info, want) {
			return true
		}
		next := filepath.Dir(cur)
		if next == cur {
			return false
		}
		cur = next
	}
}

func isK8sSubdomain(name string) bool {
	return len(name) <= maxK8sNameLength && k8sSubdomainRe.MatchString(name)
}

// validateProfileName confines a profile name to characters that survive a
// config round-trip and form a single path segment. The config loader splits
// keys on '.' and lowercases them, so "a.b" or "Prod" would save a config
// that no longer loads; the same set also rules out "..", separators and NUL
// in the certs/<config-file>/<profile> directory.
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

// validateClientPEM checks everything about the client certificate and key that
// would make the profile unusable, and returns the leaf certificate.
func validateClientPEM(certPEM, keyPEM []byte) (*x509.Certificate, error) {
	if _, err := decodePEMBlocks(secretCertKey, certPEM); err != nil {
		return nil, err
	}
	if _, err := decodePEMBlocks(secretKeyKey, keyPEM); err != nil {
		return nil, err
	}
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, fmt.Errorf("invalid client keypair (%s, %s): %w", secretCertKey, secretKeyKey, err)
	}
	leaf, err := client.ParseCertificateChain(pair)
	if err != nil {
		return nil, fmt.Errorf("invalid client certificate (%s): %w", secretCertKey, err)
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
	return leaf, nil
}

var (
	pemBegin = []byte("-----BEGIN")
	pemEnd   = []byte("-----END")
)

// decodePEMBlocks decodes every PEM block in data, allowing text such as
// bundle comments around them. pem.Decode skips input it cannot parse until it
// reaches a valid block, and so would the TLS loader later, so a damaged
// certificate would silently vanish from a chain or bundle. Each decode must
// therefore consume exactly one BEGIN and one END marker, and none may remain
// after the last block. Blocks with headers are refused because
// x509.CertPool.AppendCertsFromPEM skips them just as silently.
func decodePEMBlocks(name string, data []byte) ([]*pem.Block, error) {
	var blocks []*pem.Block
	for {
		block, rest := pem.Decode(data)
		markers := 1
		consumed := data[:len(data)-len(rest)]
		if block == nil {
			markers = 0
			consumed = data
		}
		if bytes.Count(consumed, pemBegin) != markers || bytes.Count(consumed, pemEnd) != markers {
			return nil, fmt.Errorf(
				"%s contains malformed, trailing or truncated PEM data near block %d; every BEGIN line must start a complete block",
				name, len(blocks)+1,
			)
		}
		if block == nil {
			return blocks, nil
		}
		if len(block.Headers) != 0 {
			return nil, fmt.Errorf(
				"%s PEM block %d has headers, such as those of a legacy encrypted key; only blocks without headers are allowed",
				name, len(blocks)+1,
			)
		}
		blocks = append(blocks, block)
		data = rest
	}
}

// validateCABundle is stricter than x509.CertPool.AppendCertsFromPEM, which
// skips blocks it cannot parse: a bundle with a corrupt certificate or a
// stray private key is rejected rather than written next to the profile.
func validateCABundle(caPEM []byte) error {
	blocks, err := decodePEMBlocks("CA bundle", caPEM)
	if err != nil {
		return err
	}
	if len(blocks) == 0 {
		return errors.New("CA bundle contains no PEM certificates")
	}
	for i, block := range blocks {
		if block.Type != "CERTIFICATE" {
			return fmt.Errorf("CA bundle contains a %q PEM block; only certificates are allowed", block.Type)
		}
		if _, err := x509.ParseCertificate(block.Bytes); err != nil {
			return fmt.Errorf("CA bundle certificate %d: %w", i+1, err)
		}
	}
	return nil
}

type privateFile struct {
	name string
	data []byte
}

// renamePath is replaced in tests to fail a chosen step of the directory swap.
var renamePath = os.Rename

// installProfileFiles replaces profileDir, a path from managedProfileDir, with
// a directory holding files, then runs commit. The CA, certificate and key are
// only usable as a set, so they are staged together and swapped in as one
// directory; if any step up to and including commit fails, the previous
// directory is put back. Symlinks are refused so the key cannot be written
// outside the config directory.
func installProfileFiles(profileDir string, files []privateFile, commit func() error) (err error) {
	configCertsDir := filepath.Dir(profileDir)
	certsRoot := filepath.Dir(configCertsDir)
	if err := os.MkdirAll(filepath.Dir(certsRoot), 0o750); err != nil {
		return fmt.Errorf("creating config directory: %w", err)
	}
	// Outermost first: checking the inner directory follows a symlink in the
	// outer one.
	for _, dir := range []string{certsRoot, configCertsDir} {
		if err := ensurePrivateDir(dir); err != nil {
			return err
		}
	}
	hadPrevious, err := checkProfileDir(profileDir, files)
	if err != nil {
		return err
	}

	// Staging and backup both live in a new owner-only directory with an
	// unpredictable name, so neither path can be a planted symlink. The
	// leading '.' cannot collide with a profile name.
	work, err := os.MkdirTemp(configCertsDir, "."+filepath.Base(profileDir)+".tmp-*")
	if err != nil {
		return fmt.Errorf("creating staging directory: %w", err)
	}
	staged := filepath.Join(work, "new")
	backup := filepath.Join(work, "old")
	keepWork := false
	defer func() {
		if keepWork {
			return
		}
		if rmErr := os.RemoveAll(work); rmErr != nil {
			err = errors.Join(err, fmt.Errorf("removing %q, which may hold private keys: %w", work, rmErr))
		}
	}()

	if err := writeStagedFiles(staged, files); err != nil {
		return err
	}

	if hadPrevious {
		if err := renamePath(profileDir, backup); err != nil {
			return fmt.Errorf("setting aside %q: %w", profileDir, err)
		}
	}
	restore := func(cause error) error {
		if !hadPrevious {
			return cause
		}
		if err := renamePath(backup, profileDir); err != nil {
			keepWork = true
			return errors.Join(cause, fmt.Errorf(
				"restoring %q failed; the previous files are in %q: %w", profileDir, backup, err,
			))
		}
		return cause
	}
	if err := renamePath(staged, profileDir); err != nil {
		return restore(fmt.Errorf("replacing %q: %w", profileDir, err))
	}
	if err := commit(); err != nil {
		if undoErr := renamePath(profileDir, staged); undoErr != nil {
			keepWork = hadPrevious
			return errors.Join(err, fmt.Errorf(
				"withdrawing the new files in %q failed; any previous files are in %q: %w", profileDir, backup, undoErr,
			))
		}
		return restore(err)
	}
	if hadPrevious {
		if err := moveUnmanagedFiles(backup, profileDir, files); err != nil {
			keepWork = true
			return fmt.Errorf("profile imported, but other files from %q are still in %q: %w", profileDir, backup, err)
		}
	}
	return nil
}

func writeStagedFiles(dir string, files []privateFile) (err error) {
	if err := os.Mkdir(dir, 0o700); err != nil {
		return fmt.Errorf("creating staging directory: %w", err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return fmt.Errorf("opening staging directory: %w", err)
	}
	// Windows refuses to rename a directory that still has open handles, so
	// every handle is closed before returning.
	defer func() {
		if closeErr := root.Close(); closeErr != nil && err == nil {
			err = fmt.Errorf("closing staging directory: %w", closeErr)
		}
	}()
	for _, f := range files {
		if err := writeStagedFile(root, f); err != nil {
			return fmt.Errorf("writing %q: %w", f.name, err)
		}
	}
	return nil
}

func writeStagedFile(root *os.Root, f privateFile) error {
	out, err := root.OpenFile(f.name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = out.Write(f.data)
	if err == nil {
		err = out.Sync()
	}
	return errors.Join(err, out.Close())
}

// moveUnmanagedFiles keeps files the user added to the profile directory: only
// the imported names are replaced, so anything else moves to the new directory.
// A name that already resolves there is dropped: on a case-insensitive
// filesystem an old CA.crt is the previous ca.crt and would replace the new one.
func moveUnmanagedFiles(from, to string, managed []privateFile) error {
	entries, err := os.ReadDir(from)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if slices.ContainsFunc(managed, func(f privateFile) bool { return f.name == e.Name() }) {
			continue
		}
		dst := filepath.Join(to, e.Name())
		if _, err := os.Lstat(dst); err == nil {
			continue
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if err := renamePath(filepath.Join(from, e.Name()), dst); err != nil {
			return err
		}
	}
	return nil
}

// ensurePrivateDir creates dir with mode 0700. An existing directory keeps its
// mode, which is the user's choice: everything import puts in it is owner-only.
// Only dir itself is checked for being a symlink, so the caller must have
// checked its parent, and a missing parent is an error.
func ensurePrivateDir(dir string) error {
	fi, err := os.Lstat(dir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		if err := os.Mkdir(dir, 0o700); err != nil {
			if errors.Is(err, fs.ErrExist) {
				fi, statErr := os.Lstat(dir)
				if statErr == nil && fi.IsDir() {
					return nil
				}
				if statErr == nil {
					return notADirectoryError(dir)
				}
			}
			return fmt.Errorf("creating %q: %w", dir, err)
		}
		// The umask may have removed owner bits.
		// #nosec G302 -- a directory needs the owner execute bit; 0700 is owner-only
		if err := os.Chmod(dir, 0o700); err != nil {
			return fmt.Errorf("restricting %q: %w", dir, err)
		}
	case err != nil:
		return fmt.Errorf("checking %q: %w", dir, err)
	case !fi.IsDir():
		return notADirectoryError(dir)
	}
	return nil
}

// checkProfileDir reports whether dir exists, and refuses it when it or one of
// the files to be replaced is a symlink or otherwise not what import wrote.
func checkProfileDir(dir string, files []privateFile) (bool, error) {
	fi, err := os.Lstat(dir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("checking %q: %w", dir, err)
	case !fi.IsDir():
		return false, notADirectoryError(dir)
	}
	for _, f := range files {
		path := filepath.Join(dir, f.name)
		fi, err := os.Lstat(path)
		switch {
		case err == nil && !fi.Mode().IsRegular():
			return false, fmt.Errorf("refusing to overwrite %q: not a regular file (symlinks are not followed)", path)
		case err != nil && !errors.Is(err, fs.ErrNotExist):
			return false, fmt.Errorf("checking %q: %w", path, err)
		}
	}
	return true, nil
}

func notADirectoryError(path string) error {
	return fmt.Errorf("refusing to use %q: not a directory (symlinks are not followed)", path)
}

type importK8sResult struct {
	Profile    string    `json:"profile" yaml:"profile"`
	Connect    string    `json:"connect" yaml:"connect"`
	Current    bool      `json:"current" yaml:"current"`
	SubjectCN  string    `json:"subject_cn" yaml:"subject_cn"`
	Issuer     string    `json:"issuer" yaml:"issuer"`
	NotAfter   time.Time `json:"not_after" yaml:"not_after"`
	CACert     string    `json:"ca_cert" yaml:"ca_cert"`
	ServerName string    `json:"server_name,omitempty" yaml:"server_name,omitempty"`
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
	if r.ServerName != "" {
		fmt.Fprintf(&b, "\nServer name: %s", r.ServerName)
	}
	fmt.Fprintf(&b, "\nClient cert: %s", r.ClientCert)
	fmt.Fprintf(&b, "\nClient key: %s", r.ClientKey)
	return b.String()
}

func (r importK8sResult) TableHeader() []string {
	return []string{"profile", "connect", "current", "subject_cn", "issuer", "not_after", "ca_cert", "server_name", "client_cert", "client_key"}
}

func (r importK8sResult) TableRows() [][]string {
	current := ""
	if r.Current {
		current = "*"
	}
	return [][]string{{
		r.Profile, r.Connect, current, r.SubjectCN, r.Issuer,
		r.NotAfter.Format(time.RFC3339), r.CACert, r.ServerName, r.ClientCert, r.ClientKey,
	}}
}

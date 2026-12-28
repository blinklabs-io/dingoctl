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
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/blinklabs-io/dingoctl/internal/client"
	"github.com/blinklabs-io/dingoctl/internal/config"
	"github.com/spf13/cobra"
)

const (
	checkStatusPlaintext    = "plaintext"
	checkStatusValid        = "valid"
	checkStatusExpiringSoon = "expiring_soon"
	checkStatusExpired      = "expired"
	checkStatusNotYetValid  = "not_yet_valid"
)

// newConfigCheckCmd creates the 'config check' subcommand.
func newConfigCheckCmd() *cobra.Command {
	var profileFlag string

	cmd := &cobra.Command{
		Use:   "check",
		Short: "Check a profile's TLS files and client certificate expiry",
		Long: `Check a profile's TLS settings locally, without connecting to the node.

The CA bundle must parse, every certificate in the client certificate chain
must parse, and the client certificate and key must match. The status is one
of:

  plaintext      the profile does not use TLS
  valid          TLS files are usable (with or without a client certificate)
  expiring_soon  the client certificate expires within 7 days
  expired        the client certificate has expired
  not_yet_valid  the client certificate's validity has not started

The command fails when a TLS file is missing, unreadable or mismatched, or
when the client certificate is expired or not yet valid.

Examples:
  dingoctl config check
  dingoctl config check --profile mainnet --output json`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := config.LoadFrom(selectedConfigPath())
			if err != nil {
				return err
			}
			profileName := resolveProfileName(profileFlag, cfg)
			profile := cfg.GetProfile(profileName)
			if profile == nil {
				return fmt.Errorf("profile %q does not exist", profileName)
			}

			result, err := checkProfile(profileName, profile, time.Now())
			if err != nil {
				return err
			}
			if err := GetOutputPrinter().Print(result); err != nil {
				return err
			}
			switch result.Status {
			case checkStatusExpired:
				return fmt.Errorf(
					"profile %q: client certificate %q expired at %s",
					profileName, profile.ClientCert, result.NotAfter.Format(time.RFC3339),
				)
			case checkStatusNotYetValid:
				return fmt.Errorf(
					"profile %q: client certificate %q is not valid until %s",
					profileName, profile.ClientCert, result.NotBefore.Format(time.RFC3339),
				)
			}
			return nil
		},
	}

	cmd.Flags().StringVar(&profileFlag, "profile", "", "profile name (default: $DINGOCTL_PROFILE, then the current profile)")

	return cmd
}

// checkProfile mirrors the TLS decisions persistentPreRun and buildTransport
// make for a profile, so a profile that passes here connects the same way.
func checkProfile(name string, p *config.Profile, now time.Time) (configCheckResult, error) {
	result := configCheckResult{
		Profile:    name,
		Connect:    p.Connect,
		TLS:        p.TLS || p.Insecure || p.CACert != "" || p.ClientCert != "" || p.ClientKey != "",
		Insecure:   p.Insecure,
		CACert:     p.CACert,
		ServerName: p.ServerName,
		ClientCert: p.ClientCert,
		ClientKey:  p.ClientKey,
	}
	if !result.TLS {
		result.Status = checkStatusPlaintext
		return result, nil
	}

	if p.CACert != "" {
		data, err := os.ReadFile(p.CACert)
		if err != nil {
			return result, fmt.Errorf("profile %q: reading CA cert: %w", name, err)
		}
		if !x509.NewCertPool().AppendCertsFromPEM(data) {
			return result, fmt.Errorf("profile %q: no valid PEM certificates found in %q", name, p.CACert)
		}
	}

	if p.ClientCert == "" && p.ClientKey == "" {
		result.Status = checkStatusValid
		return result, nil
	}
	if p.ClientCert == "" || p.ClientKey == "" {
		return result, fmt.Errorf("profile %q: client_cert and client_key must be provided together", name)
	}
	pair, err := tls.LoadX509KeyPair(p.ClientCert, p.ClientKey)
	if err != nil {
		return result, fmt.Errorf("profile %q: loading mTLS keypair (%q, %q): %w", name, p.ClientCert, p.ClientKey, err)
	}
	leaf, err := client.ParseCertificateChain(pair)
	if err != nil {
		return result, fmt.Errorf("profile %q: client certificate %q: %w", name, p.ClientCert, err)
	}

	info := client.InspectCertificate(leaf, now)
	notBefore := info.NotBefore.UTC()
	notAfter := info.NotAfter.UTC()
	result.SubjectCN = info.SubjectCN
	result.Issuer = info.Issuer
	result.NotBefore = &notBefore
	result.NotAfter = &notAfter
	result.Remaining = info.Remaining.Round(time.Second).String()
	switch {
	case info.Expired:
		result.Status = checkStatusExpired
	case info.NotYetValid:
		result.Status = checkStatusNotYetValid
	case info.ExpiringSoon:
		result.Status = checkStatusExpiringSoon
	default:
		result.Status = checkStatusValid
	}
	return result, nil
}

type configCheckResult struct {
	Profile    string     `json:"profile" yaml:"profile"`
	Connect    string     `json:"connect" yaml:"connect"`
	TLS        bool       `json:"tls" yaml:"tls"`
	Insecure   bool       `json:"insecure" yaml:"insecure"`
	CACert     string     `json:"ca_cert,omitempty" yaml:"ca_cert,omitempty"`
	ServerName string     `json:"server_name,omitempty" yaml:"server_name,omitempty"`
	ClientCert string     `json:"client_cert,omitempty" yaml:"client_cert,omitempty"`
	ClientKey  string     `json:"client_key,omitempty" yaml:"client_key,omitempty"`
	SubjectCN  string     `json:"subject_cn,omitempty" yaml:"subject_cn,omitempty"`
	Issuer     string     `json:"issuer,omitempty" yaml:"issuer,omitempty"`
	NotBefore  *time.Time `json:"not_before,omitempty" yaml:"not_before,omitempty"`
	NotAfter   *time.Time `json:"not_after,omitempty" yaml:"not_after,omitempty"`
	Remaining  string     `json:"remaining,omitempty" yaml:"remaining,omitempty"`
	Status     string     `json:"status" yaml:"status"`
}

func (r configCheckResult) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "Profile: %s", r.Profile)
	fmt.Fprintf(&b, "\nConnect: %s", r.Connect)
	fmt.Fprintf(&b, "\nTLS: %t", r.TLS)
	if r.Insecure {
		b.WriteString("\nInsecure: true")
	}
	if r.CACert != "" {
		fmt.Fprintf(&b, "\nCA cert: %s", r.CACert)
	}
	if r.ServerName != "" {
		fmt.Fprintf(&b, "\nServer name: %s", r.ServerName)
	}
	if r.ClientCert != "" {
		fmt.Fprintf(&b, "\nClient cert: %s", r.ClientCert)
		fmt.Fprintf(&b, "\nClient key: %s", r.ClientKey)
	}
	if r.NotAfter != nil {
		fmt.Fprintf(&b, "\nSubject CN: %s", r.SubjectCN)
		fmt.Fprintf(&b, "\nIssuer: %s", r.Issuer)
		fmt.Fprintf(&b, "\nNot before: %s", r.NotBefore.Format(time.RFC3339))
		fmt.Fprintf(&b, "\nNot after: %s", r.NotAfter.Format(time.RFC3339))
		fmt.Fprintf(&b, "\nRemaining: %s", r.Remaining)
	}
	fmt.Fprintf(&b, "\nStatus: %s", r.Status)
	return b.String()
}

func (r configCheckResult) TableHeader() []string {
	return []string{
		"profile", "connect", "tls", "insecure", "subject_cn", "issuer",
		"not_before", "not_after", "remaining",
		"ca_cert", "server_name", "client_cert", "client_key", "status",
	}
}

func (r configCheckResult) TableRows() [][]string {
	var notBefore, notAfter string
	if r.NotBefore != nil {
		notBefore = r.NotBefore.Format(time.RFC3339)
	}
	if r.NotAfter != nil {
		notAfter = r.NotAfter.Format(time.RFC3339)
	}
	return [][]string{{
		r.Profile, r.Connect, strconv.FormatBool(r.TLS), strconv.FormatBool(r.Insecure),
		r.SubjectCN, r.Issuer, notBefore, notAfter, r.Remaining,
		r.CACert, r.ServerName, r.ClientCert, r.ClientKey, r.Status,
	}}
}

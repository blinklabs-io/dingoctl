# dingoctl

The only way to control a Dingo in the wild

## Overview

`dingoctl` is the command-line interface for managing a running Dingo node. It communicates with the node over the Bark gRPC API.

## Installation

```bash
go install github.com/blinklabs-io/dingoctl@latest
```

Or build from source:

```bash
git clone https://github.com/blinklabs-io/dingoctl.git
cd dingoctl
go build
```

## Quick Start

Connect to a local Dingo node:

```bash
dingoctl --connect localhost:8080 <command>
```

With TLS:

```bash
dingoctl --connect mainnet.example.com:443 --tls <command>
```

## Configuration

`dingoctl` supports a flexible configuration system with profiles, making it easy to manage connections to multiple Dingo nodes.

### Configuration File

Configuration is stored at `~/.config/dingoctl/config.yaml` (XDG-compliant).
`--config <file>` or `DINGOCTL_CONFIG` selects another file.

Example configuration:

```yaml
current_profile: default

profiles:
  default:
    connect: localhost:8080
    timeout: 30s
    output: text

  mainnet:
    connect: mainnet.example.com:443
    tls: true
    timeout: 60s
    output: json
```

### Profile Management

```bash
# List all profiles
dingoctl config list

# Switch to a different profile
dingoctl config use mainnet

# Get a configuration value
dingoctl config get connect

# Set a configuration value
dingoctl config set connect localhost:8080
dingoctl config set --profile mainnet tls true
```

### Importing mTLS Credentials from Kubernetes

`config import-k8s` builds an mTLS profile from a Kubernetes TLS Secret
holding `tls.crt` and `tls.key`, for example one issued by cert-manager:

```bash
# Read the Secret with kubectl; its own ca.crt is the server CA bundle
dingoctl config import-k8s --secret dingoctl-client -n dingo \
  --connect bark.example.com:443 --use

# Server CA bundle published separately, e.g. by trust-manager
dingoctl config import-k8s --secret dingoctl-client -n dingo \
  --ca-configmap cluster-ca-bundle --ca-key ca.crt

# Offline, from a manifest file or stdin
kubectl get secret dingoctl-client -o yaml | \
  dingoctl config import-k8s --from-file - --profile mainnet

# Through a port-forward, which the server certificate does not list
kubectl port-forward -n cardano svc/dingo-node 3003 &
dingoctl config import-k8s --secret dingoctl-client -n cardano \
  --ca-configmap cluster-ca-bundle \
  --connect 127.0.0.1:3003 --server-name dingo-node.cardano.svc
```

- `--context`, `--namespace`/`-n` and `--kubeconfig` are passed to kubectl.
- The CA bundle comes from `--ca-file`, `--ca-secret` or `--ca-configmap` when
  one is given. Otherwise an existing profile keeps the CA bundle it has, and a
  profile without a usable one takes the Secret's own `ca.crt`. Import fails if
  no CA bundle is found.
- The Secret's `ca.crt` is the CA that issued the client certificate. When a
  different CA issued the server's, name that one on the first import; later
  imports that only renew the client certificate keep it. To replace a kept
  bundle with the Secret's, pass `--ca-key ca.crt`; `--ca-key` also names
  another key in the Secret, or in the `--ca-secret` or `--ca-configmap` object.
- `--server-name <name>` sets the profile's `server_name`, the DNS name or IP
  address the server certificate is verified against. Without it the host in
  `connect` is used. Set it when that host is not in the certificate, such as
  `127.0.0.1` through `kubectl port-forward` or a Tailscale address. A
  certificate issued for a Kubernetes Service lists
  `<node>.<namespace>.svc`.
- The keypair, every certificate in the client chain, and the CA bundle are
  validated before anything is written. Comments and other text around the PEM
  blocks are kept; a malformed or truncated block, or one with PEM headers such
  as a legacy encrypted key, is rejected.
- The files go to `certs/<config-file>/<profile>/` next to the config file in
  use, including one selected with `--config`, with mode `0600`. For example,
  profile `mainnet` of `config.yaml` uses `certs/config.yaml/mainnet/`, so config
  files in one directory can hold profiles of the same name. The profile is set
  to `tls: true` with `ca_cert`, `client_cert` and `client_key` pointing at them.
  A kept CA bundle from outside `certs/` stays where it is; one from `certs/`
  is copied into the profile's own directory.
- The files are replaced together. If the import fails, the previous files are
  kept.
- The profile defaults to the Secret name. Profile names may contain only
  lowercase letters, digits, `-` and `_`, so a Secret name containing `.`
  needs `--profile`.
- An existing profile keeps its `connect`, `server_name`, `timeout` and
  `output` unless `--connect` or `--server-name` is given; `--server-name ""`
  clears the name. A new profile defaults to `localhost:8080`.

### Checking a Profile

`config check [--profile <name>]` inspects a profile's TLS files locally.
Without `--profile` it checks `DINGOCTL_PROFILE`, then the current profile. It
reports the TLS file paths, the server name when set, the client certificate's subject CN, issuer,
validity window, time remaining, and a status: `plaintext`, `valid`,
`expiring_soon` (within 7 days), `expired` or `not_yet_valid`. It exits
non-zero when a TLS file is missing, corrupt or mismatched, or the certificate
is expired or not yet valid.

Every command that connects refuses an expired or not-yet-valid client
certificate before dialing, and prints a warning to stderr when it expires
within 7 days.

### Environment Variables

Override any configuration setting with environment variables:

```bash
export DINGOCTL_PROFILE=mainnet
export DINGOCTL_CONNECT=localhost:8080
export DINGOCTL_TIMEOUT=60s
export DINGOCTL_OUTPUT=json
```

### Priority Order

Settings are applied in this order (highest to lowest priority):

1. Command-line flags
2. Environment variables (`DINGOCTL_*`)
3. Profile settings (from config file)
4. Defaults

## Usage

```bash
dingoctl [flags] <command> [args]
```

### Commands

- `version`: Print CLI and node version information
- `completion [bash|zsh|fish|powershell]`: Generate shell completion scripts
- `config`: Manage local dingoctl profiles and settings
- `database`: Manage snapshots, restore, truncate, and operation status
- `events`: List event types, print event schemas, and stream events
- `stop`: Gracefully stop the connected Dingo node
- `restart`: Gracefully restart the connected Dingo node
- `status`: Show lifecycle state, health, uptime, and sync status

### Events

Read-only access to the node's EventBus over Bark's EventService. Publishing
is not exposed.

```bash
dingoctl events list                      # event types the node accepts
dingoctl events schema chain.update       # payload fields of one type
dingoctl events subscribe                 # stream every event until Ctrl+C
dingoctl --output json events subscribe --type 'chain.update'
```

`events subscribe` flags:

- `--type <name|pattern>`: registered event type or category pattern such as
  `peergov.*`; repeatable. Default is every type.
- `--origin-node <id>`: only events from this origin node; repeatable.
- `--filter <expr>`: client-side filter, `key=value` or `key!=value`, where
  the value may use `*` and `?` wildcards. Repeatable; every filter must
  match. Keys are `type`, `origin_node_id`, `id`, `sequence`, and
  `data.<field>` for a field of the decoded payload (nested fields as
  `data.rollback.to_slot`). An event that lacks a key never matches `=`.
  Payload fields can only be filtered for payload types this dingoctl build
  knows; others carry a `data_type` and no `data`.
- `--reliable`: acknowledged at-least-once delivery (SubscribeWithAck)
  instead of the default at-most-once Subscribe. Events are acknowledged
  after they are written (including ones a filter drops), a reconnect
  resumes from the last acknowledged event, and redelivered events are
  skipped by sequence.
- `--subscriber-id <id>` and `--from-sequence <n>`: with `--reliable`, resume
  a named subscription across runs. The default id is random.

Output follows `--output`: one line per event in text and table, one compact
JSON object per line with `json` (newline-delimited, suited to `jq` and
scripts), and one `---`-separated document per event with `yaml`.

A dropped connection, such as the node restarting, is retried with
exponential backoff (capped at 5 seconds) until the stream is stopped; other
transient errors, such as a subscriber limit, are retried within the retry
budget, which resets whenever an event arrives. A message goes to stderr on
each reconnect. In at-most-once mode, events published while disconnected are
lost. SIGINT and SIGTERM stop the stream once the event being written is
complete and exit with status 130 and 143 respectively. Other failures use
the usual exit codes.

### Global Flags

- `--connect <address>`: Node address (host:port)
- `--profile <name>`: Config profile to use
- `--tls`: Use TLS
- `--insecure`: Skip TLS certificate verification
- `--ca-cert <path>`: Path to CA certificate
- `--client-cert <path>`: Path to client certificate for mTLS
- `--client-key <path>`: Path to client key for mTLS
- `--timeout <duration>`: Request timeout (e.g., 30s, 1m)
- `--output <format>`: Output format (text, json, yaml, table)
- `--quiet`: Suppress non-error output
- `--verbose`: Enable verbose output

## Connecting

`dingoctl` talks to a Dingo node over Bark's gRPC API. Point it at your node
with `--connect` (or `$DINGOCTL_CONNECT`), e.g. `--connect
localhost:9091`.

### TLS and mTLS

- `--tls` (or `--insecure`, which implies it): use TLS. `--ca-cert` trusts a
  custom CA instead of the system pool.
- **`--tls` is required for every command — including read-only ones like
  `database info` — against any node that has the database lifecycle
  service enabled** (`barkPort` + `databaseLifecycle.snapshotDir`
  configured on the node). That node's TLS cert/key become mandatory
  server-side, so it no longer has a plaintext listener at all; connecting
  without `--tls` fails at the transport level before any RPC — including
  a purely read-only one — is even attempted. If you get a connection
  error on a command that used to work with no flags at all, this is
  almost always why: the node you're pointed at now requires TLS across
  the board, not just for destructive commands.
- `--client-cert`/`--client-key`: present a client certificate for mutual
  TLS. This is **additionally required** against a node that has
  `barkClientCaFilePath` configured, for `snapshot create`, `snapshot
  delete`, `snapshot verify`, `restore`, `truncate`, and `cancel`
  specifically. In addition, Bark's `LifecycleService` is mTLS-protected,
  so every lifecycle command (`status`, `version` node lookup, `stop`, and
  `restart`) also requires `--client-cert`/`--client-key` on such nodes.
  Without a client cert, those commands fail at the TLS/auth boundary
  before RPC dispatch. `stop`/`restart` also require an authorized operator
  principal; an authenticated but unauthorized cert is rejected with
  permission denied. Ask whoever operates the node for a certificate signed
  by its configured CA and mapped to the required role.

All of the above can also be set per-profile in the config file; see
`dingoctl config --help`.

## License

Apache 2.0 - see [LICENSE](LICENSE) for details.

# CLI and environment variables

## Commands and exit codes

Without a command, the program runs the proxy core. A first argument that is not a flag is taken as a command; a misspelled name suggests the closest command and does not start the proxy.

| Command | Purpose |
| --- | --- |
| `generate <kind>` | [Generate credentials and keys](#generate-credentials-and-keys) |
| `age <command>` | [Encrypt or decrypt a configuration](#age-configuration-encryption) |
| `convert-ruleset` | [Convert a rule set](#rule-set-conversion) |
| `convert-links` | [Convert share links](#convert-share-links) |
| `help` | List all commands and flags |
| `version` | Print the version, same as `-v` |

| Exit code | Meaning |
| --- | --- |
| 0 | Success |
| 1 | Runtime or configuration failure |
| 2 | Wrong usage, such as an unknown command, flag, or `-test-format` value |

Extra arguments after the flags are ignored with a warning.

## Main-program flags

| Flag | Environment variable | Description |
| --- | --- | --- |
| `-d <dir>` | `CLASH_HOME_DIR` | Configuration and data home directory |
| `-f <file>` | `CLASH_CONFIG_FILE` | Configuration file; `-` means stdin |
| `--config <base64>` | `CLASH_CONFIG_STRING` | Base64-encoded YAML |
| `--age-secret-key <key>` | `CLASH_AGE_SECRET_KEY` | Age decryption secret key |
| `--ext-ui <dir>` | `CLASH_OVERRIDE_EXTERNAL_UI_DIR` | Override the external UI directory |
| `--ext-ctl <addr>` | `CLASH_OVERRIDE_EXTERNAL_CONTROLLER` | Override the HTTP Controller address |
| `--ext-ctl-tls <addr>` | `CLASH_OVERRIDE_EXTERNAL_CONTROLLER_TLS` | Override the HTTPS Controller address |
| `--ext-ctl-unix <path>` | `CLASH_OVERRIDE_EXTERNAL_CONTROLLER_UNIX` | Override the Unix socket |
| `--ext-ctl-pipe <path>` | `CLASH_OVERRIDE_EXTERNAL_CONTROLLER_PIPE` | Override the Windows named pipe |
| `--ext-ctl-routing-mark <n>` | `CLASH_OVERRIDE_EXTERNAL_CONTROLLER_ROUTING_MARK` | Linux Controller socket mark |
| `--secret <secret>` | `CLASH_OVERRIDE_SECRET` | Override the ordinary Controller secret |
| `--post-up <command>` | `CLASH_POST_UP` | Run a shell command after the runtime starts |
| `--post-down <command>` | `CLASH_POST_DOWN` | Run a shell command during shutdown |
| `-keep-running` | `CLASH_KEEP_RUNNING` | Default `false`. Stay up when a valid configuration cannot be applied, so it can be inspected and fixed through the Controller; a configuration that does not parse still exits |
| `-m` | — | Enable geodata mode |
| `-t` | — | [Check the configuration](#check-a-configuration) and exit |
| `-strict` | — | With `-t`, warnings also exit with code 1 |
| `-test-format <text\|json>` | — | With `-t`, select the output format, default `text` |
| `-v` | — | Print version, platform, Go, build time, and tags |

::: danger Shell commands
`--post-up` and `--post-down` run through the system shell. Do not let an API, user input, or an untrusted configuration source control these values.
:::

## Configuration source examples

```sh
# Default <home>/config.yaml
aster-core

# Explicit home and file
aster-core -d /etc/mihomo -f /etc/mihomo/config.yaml

# stdin
aster-core -d /etc/mihomo -f -

# Base64
aster-core --config "$(base64 -w0 config.yaml)"
```

Empty content from stdin or `--config` is an error; the program does not fall back to `config.yaml`.

## Check a configuration

```sh
aster-core -f config.yaml -t
```

`-t` neither creates a configuration file nor applies the configuration. A missing file exits with code 1. Geo databases that the configuration needs and that are missing are still downloaded into the home directory.

The text format lists every error and at most 20 warnings. Warnings do not fail the check unless you add `-strict`.

For scripts and editors, use JSON:

```sh
aster-core -f config.yaml -t -test-format json
```

stdout carries exactly one JSON document and logs go to stderr. The actual output is a single line; it is wrapped here for reading:

```json
{
  "valid": false,
  "source": "/path/config.yaml",
  "issues": [
    {
      "severity": "error",
      "path": "proxies[37].type",
      "line": 120,
      "column": 5,
      "message": "…",
      "hint": "…"
    }
  ]
}
```

- `valid` matches the exit code, so with `-strict` it is `false` for warnings too.
- `issues` contains every error and warning, and is `[]` when there is nothing to report.
- `severity` is `error` or `warning`; `path`, `line`, `column`, and `hint` are left out when unknown.
- For an Age-encrypted configuration, ` (decrypted)` is appended to `source`, and positions refer to the decrypted content.

## Generate credentials and keys

Running `aster-core generate` without arguments lists every kind. Results go to stdout; errors and usage go to stderr.

### UUID

```sh
aster-core generate uuid
```

### Shadowsocks password

```sh
aster-core generate ss-password 256
```

The argument is the password size in bits: `128`, `256`, or `512`.

### REALITY X25519

```sh
aster-core generate reality-keypair
```

Prints `PrivateKey` and `PublicKey`. The server uses the private key; the client uses the public key.

### WireGuard

```sh
aster-core generate wg-keypair
```

### ECH

```sh
aster-core generate ech-keypair example.com
```

### VLESS Encryption

```sh
aster-core generate vless-mlkem768
aster-core generate vless-x25519
```

You can pass an existing seed/private key. The command also prints suggested server and client settings.

### Sudoku

```sh
aster-core generate sudoku-keypair
```

## Age configuration encryption

```sh
# X25519 identity
aster-core age keygen

# ML-KEM-768 + X25519 hybrid identity
aster-core age keygen-pq

# Convert a secret key to a public recipient
aster-core age convert <secret-key>

# Encrypt and decrypt; source/target may be - for stdio
aster-core age encrypt <public-key> <source> <target>
aster-core age decrypt <secret-key> <source> <target>
```

`age decrypt` creates its output file with mode `0600`, and `age encrypt` with `0644` (subject to the umask). Existing files keep their permissions. Errors and usage go to stderr.

## Rule-set conversion

```sh
aster-core convert-ruleset <behavior> <format> <source> <target>
```

`behavior` is `domain` or `ipcidr`; `classical` is not supported. `format` is the format of the source file:

| `format` | Conversion |
| --- | --- |
| `yaml` | YAML to MRS |
| `text` | Text to MRS |
| `mrs` | MRS back to text |

The target file is written only after a successful conversion; a failed conversion leaves an existing file untouched. Errors and usage go to stderr.

## Convert share links

`convert-links` converts share links or a Base64 subscription into YAML proxies:

```sh
# Paste links on stdin to keep them out of the shell history; finish with Ctrl+D (Ctrl+Z, then Enter on Windows)
aster-core convert-links -

# Read a file and write a complete configuration that can be started directly
umask 077
aster-core convert-links -profile links.txt > config.yaml
aster-core -f config.yaml -t
```

The source is a file or `-` (stdin) with one link per line or a whole Base64 subscription. Options go before the source.

::: warning The output contains credentials
The output contains credentials such as UUIDs and passwords. Check the file permissions before you save it: on Linux and macOS run `umask 077` first, or `chmod 600` for an existing file. Do not paste the output in public places.
:::

- Without options, only the `proxies` section is written, ready to be pasted into an existing configuration.
- `-profile` writes a complete configuration: `mixed-port: 7890`, `allow-lan: false`, all nodes, a `select` group named `PROXY`, and the rule `MATCH,PROXY`. The Controller stays disabled.
- Nodes without a name are called `<type>-<number>`, for example `vless-1`. A suffix such as `-01` is added to duplicate names and to the built-in names (`DIRECT`, `REJECT`, `REJECT-DROP`, `PASS`, `PASS-RULE`, `COMPATIBLE`, `GLOBAL`), and with `-profile` also to `PROXY`.
- Empty options and options the core does not use are left out.

Messages go to stderr and contain neither links nor credentials. The last line is the total:

```text
skipped line 3 (snell): unsupported link scheme
skipped node "Tokyo" (vless): invalid REALITY public key
warning: node "Office" (socks5) does not verify the server certificate (skip-cert-verify: true)
2 converted, 2 skipped
```

`converted` is the number of nodes in the output and `skipped` is the number of `skipped` messages before it; neither is a number of lines. A `mierus` link becomes one node for each port. When only some of its ports are invalid, the other ports are still written and a `skipped` message is printed as well, so the two numbers can add up to more than the number of links.

Line numbers refer to the content after Base64 decoding. When an error message could repeat an option of the node, only `invalid options` is shown. `socks` and `http` links always produce `skip-cert-verify: true`; change it to `false` if the server certificate is valid.

| Exit code | Meaning |
| --- | --- |
| 0 | Everything was converted, or the help was shown (`-h`) |
| 1 | Read or write error, skipped items, or no links at all. The nodes that can be converted are still written; stdout is empty when there are none |
| 2 | Wrong usage |

## Advanced environment variables

| Variable | Purpose |
| --- | --- |
| `XDG_CONFIG_HOME` | Configuration root used when the default Mihomo directory does not exist |
| `SAFE_PATHS` | Extra allowed file roots, using the OS path-list separator |
| `SKIP_SAFE_PATH_CHECK` | Disable safe-path checks entirely |
| `DISABLE_EMBED_CA` | Do not use the embedded CA bundle |
| `DISABLE_SYSTEM_CA` | Do not load system CAs |
| `DISABLE_SYSTEM_HOSTS` | Do not query system hosts |
| `DISABLE_LOOPBACK_DETECTOR` | Disable the loopback connection detector |
| `FORCE_ANET` | Force the anet path |
| `HOST_PROC` | Linux procfs root, default `/proc` |
| `SKIP_SYSTEM_IPV6_CHECK` | Skip system IPv6 capability detection |
| `DISABLE_NFTABLES` | Do not use nftables for TUN auto-redirect |
| `DISABLE_OVERRIDE_ANDROID_VPN` | Disable Android VPN interface override |
| `LISTEN_NAMEDPIPE_SDDL` | Windows named-pipe SDDL |
| `QUIC_GO_DISABLE_GSO` | Disable quic-go GSO |
| `QUIC_GO_DISABLE_ECN` | Disable quic-go ECN |

## Signals and shutdown

| Signal | Behavior |
| --- | --- |
| `SIGHUP` | Reapply configuration; file mode rereads the file |
| `SIGINT` | Graceful shutdown |
| `SIGTERM` | Graceful shutdown |

When reapplying after `SIGHUP` fails, the error is logged and the core keeps running. When a valid configuration cannot be applied at startup, the core cleans up and exits with code 1; with `-keep-running` it stays up.

A `SIGHUP` received during startup is carried out after the first apply (and `--post-up`) has finished. When `SIGINT` or `SIGTERM` arrives while the configuration is being applied or `--post-up` is running, the core waits at most 2 more seconds for that step, then cleans up and exits with code 0; a step that finishes within the 2 seconds is handled as usual. If the core is stopped before the first apply or `--post-up` has finished, `--post-down` does not run; if it is stopped during a reload, `--post-down` runs as usual.

A graceful shutdown runs runtime shutdown, closes listeners, cleans automatic iptables, saves fake-IP, and flushes Aster traffic.

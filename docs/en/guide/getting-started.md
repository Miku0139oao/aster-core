# Quick start

::: tip Want a complete, follow-along walkthrough?
This page is a short launch reference. To go from a release, the first remote node, and a full DNS/rules profile through to `curl` verification, read [Your first proxy profile](/en/tutorials/first-proxy).
:::

## Requirements

- Go 1.27.5 or newer when building from source.
- Ordinary HTTP/SOCKS use does not need root.
- TUN, TProxy, Redir, iptables, or low ports may need root, capabilities, or platform privileges.
- `with_gvisor` is the standard tag for official releases.

## Get Aster Core

Pick the file for your operating system and CPU architecture on [Downloads](/en/downloads). Only the rolling prerelease [`Prerelease-main`](https://github.com/Miku0139oao/aster-core/releases/tag/Prerelease-main) exists so far; no official numbered `v*` release has been published. On older x86-64 CPUs, prefer `amd64-v1`.

Unix-like binaries are `.gz` files named `aster-core-<os>-<arch>-alpha-main-<sha7>.gz`. Put the binary asset and [`checksums.txt`](https://github.com/Miku0139oao/aster-core/releases/download/Prerelease-main/checksums.txt) from the same release in one directory. Check the compressed file first, then decompress it and make it executable:

```sh
sha256sum --check --ignore-missing checksums.txt
gzip -dc ./aster-core-OS-ARCH-alpha-main-SHA7.gz > ./aster-core
chmod +x aster-core
./aster-core -v
```

`checksums.txt` lists the whole release. When you download a single asset, `--ignore-missing` skips the files you do not have but still verifies the one in the current directory.

Windows assets are `.zip` files. The extracted file is `aster-core-windows-<arch>.exe`; rename it to `aster-core.exe`, then run `.\aster-core.exe -v`. The asset suffix follows `version.txt` in the release. Do not change it to a tag that does not exist on that release page.

### Build from source

```sh
git clone https://github.com/Miku0139oao/aster-core.git
cd aster-core
go mod download
CGO_ENABLED=0 go build -tags with_gvisor -trimpath -o aster-core .
./aster-core -v
```

In PowerShell you can set:

```powershell
$env:CGO_ENABLED = "0"
go build -tags with_gvisor -trimpath -o aster-core.exe .
```

## Create a minimal configuration

Create `config/config.yaml`:

```yaml
mixed-port: 7890
allow-lan: false
mode: rule
log-level: info

external-controller: 127.0.0.1:9090
secret: "replace-this-controller-secret"

dns:
  enable: true
  enhanced-mode: fake-ip
  nameserver:
    - system

rules:
  - MATCH,DIRECT
```

This profile only proves the core can start:

- `127.0.0.1:7890`: HTTP and SOCKS mixed proxy.
- `127.0.0.1:9090`: Controller API.
- `MATCH,DIRECT`: every flow goes direct; no remote proxy is used.

::: warning
This is not a production proxy profile. Traffic only starts going through a remote node after you add proxies, a proxy group, and routing rules.
:::

## Validate the configuration

```sh
./aster-core -d ./config -f ./config/config.yaml -t
```

On success you will see:

```text
configuration file ... test is successful
```

`-t` only parses and validates. It does not start listeners or create a configuration file; a missing file exits with code 1. See [Check a configuration](/en/reference/cli#check-a-configuration) for more options.

## Start

```sh
./aster-core -d ./config -f ./config/config.yaml
```

Test the proxy:

```sh
curl -x http://127.0.0.1:7890 https://example.com/
```

Test the Controller:

```sh
curl \
  -H 'Authorization: Bearer replace-this-controller-secret' \
  http://127.0.0.1:9090/version
```

## Reload and stop

Unix:

```sh
kill -HUP <pid>   # re-read a file-backed configuration
kill -TERM <pid>  # graceful shutdown
```

In file mode, `SIGHUP` re-reads the disk. Stdin or Base64 mode only reapplies the bytes kept in memory at startup.

## Next steps

- [Build your first complete proxy profile](/en/tutorials/first-proxy)
- [Routing and DNS](/en/tutorials/routing-dns)
- [Configuration sources and safe paths](/en/guide/configuration)
- [Add proxies and proxy groups](/en/reference/outbounds)
- [Configure rules and DNS](/en/reference/routing-dns)
- [Enable Aster user management](/en/aster/overview)
- [Deploy with Docker](/en/deployment/docker)

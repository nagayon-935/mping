# Installation

← [README](../../README.md)

## Installation

### Pre-built binary (recommended)

The quickest way to install the latest release to `/usr/local/bin/mping` on Linux or macOS is with `curl`:

```bash
curl -fsSL https://raw.githubusercontent.com/nagayon-935/mping/main/install.sh | sudo sh
```

The script detects your OS and architecture (`linux` `amd64`/`arm64`, `darwin` `arm64`), downloads the latest release archive from GitHub Releases, installs `mping` to `/usr/local/bin/mping`, and configures the required privileges (`setcap` on Linux, `setuid` + code signing on macOS).

Optional settings with the one-liner:

```bash
# Install a specific version (replace vX.Y.Z with a tag from the Releases page)
curl -fsSL https://raw.githubusercontent.com/nagayon-935/mping/main/install.sh | sudo MPING_VERSION=vX.Y.Z sh

# Install to a custom directory
curl -fsSL https://raw.githubusercontent.com/nagayon-935/mping/main/install.sh | sudo INSTALL_DIR=/opt/mping/bin sh

# Allow setuid on Linux when setcap is unavailable
curl -fsSL https://raw.githubusercontent.com/nagayon-935/mping/main/install.sh | sudo sh -s -- --allow-setuid
```

#### Manual archive download

You can also download the archive for your platform from the [Releases](https://github.com/nagayon-935/mping/releases) page and run the bundled `install.sh`. To use mping on Windows, run the Linux build inside WSL.

These guides describe the current source tree. Release binaries can differ by version; build from this source tree to use the functionality described here. The commands below look up the tag of the latest release and download it. To use another version, set `VERSION` to its tag instead.

#### Linux (amd64)

```bash
# Download and extract the latest version
VERSION=$(curl -fsSLI -o /dev/null -w '%{url_effective}' https://github.com/nagayon-935/mping/releases/latest | sed 's#.*/##')
curl -fLO "https://github.com/nagayon-935/mping/releases/download/${VERSION}/mping-${VERSION}-linux-amd64.tar.gz"
tar -xzf "mping-${VERSION}-linux-amd64.tar.gz"

# Install (grants CAP_NET_RAW via setcap)
sudo ./install.sh
```

#### Linux (arm64 — e.g. Raspberry Pi, AWS Graviton)

```bash
VERSION=$(curl -fsSLI -o /dev/null -w '%{url_effective}' https://github.com/nagayon-935/mping/releases/latest | sed 's#.*/##')
curl -fLO "https://github.com/nagayon-935/mping/releases/download/${VERSION}/mping-${VERSION}-linux-arm64.tar.gz"
tar -xzf "mping-${VERSION}-linux-arm64.tar.gz"
sudo ./install.sh
```

#### macOS (Apple Silicon)

```bash
VERSION=$(curl -fsSLI -o /dev/null -w '%{url_effective}' https://github.com/nagayon-935/mping/releases/latest | sed 's#.*/##')
curl -fLO "https://github.com/nagayon-935/mping/releases/download/${VERSION}/mping-${VERSION}-darwin-arm64.tar.gz"
tar -xzf "mping-${VERSION}-darwin-arm64.tar.gz"
sudo ./install.sh
```

`install.sh` copies the binary to `INSTALL_DIR` (default: `/usr/local/bin`) and sets the appropriate privilege:

* **Linux** — `setcap cap_net_raw+ep`. If `setcap` is missing, install `libcap2-bin` (Debian/Ubuntu) or `libcap` (Fedora/Arch) and rerun `sudo ./install.sh`. To explicitly allow setuid, run `sudo ./install.sh --allow-setuid` or `sudo MPING_ALLOW_SETUID=1 ./install.sh`.
* **macOS** — `chown root` + `chmod u+s` (setuid)

It also adds [tab completion](./usage.md#shell-completion) to your zsh or bash startup file (set `MPING_NO_COMPLETION=1` to skip this).

To install to a different directory:

```bash
sudo mkdir -p /opt/mping/bin
sudo INSTALL_DIR=/opt/mping/bin ./install.sh
export PATH="/opt/mping/bin:$PATH"
```

After installation, run mping **without** `sudo`:

```bash
mping google.com 1.1.1.1
```

### Build from source

**Requirements:** Go 1.26.11 or later

```bash
git clone https://github.com/nagayon-935/mping.git
cd mping
```

#### Using make

```bash
# Build only
make build

# Build + install (setuid on macOS; setcap on Linux)
make install
```

`make install` rebuilds the binary and runs `sudo ./install.sh`, which installs it to `/usr/local/bin/mping` by default and grants the platform-specific privileges described above. If another `mping` appears earlier in your PATH, that copy will still run: check with `type -a mping`. After moving or removing an old copy, clear the shell's command cache with `hash -r`.

#### Using go build directly

```bash
go build -o mping ./cmd/main
sudo ./install.sh
```

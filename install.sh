#!/bin/sh
set -eu

REPO="${MPING_REPO:-nagayon-935/mping}"
INSTALL_DIR="${INSTALL_DIR:-/usr/local/bin}"
BINARY="mping"
VERSION="${MPING_VERSION:-}"
allow_setuid=${MPING_ALLOW_SETUID:-0}
if [ "$#" -gt 0 ]; then
  if [ "$#" -ne 1 ] || [ "$1" != --allow-setuid ]; then
    echo "Usage: ./install.sh [--allow-setuid]" >&2
    exit 1
  fi
  allow_setuid=1
fi

if [ "$(id -u)" -ne 0 ]; then
  echo "Please run as root (e.g., sudo ./install.sh)" >&2
  exit 1
fi

OS="$(uname -s)"
use_setcap=0
if [ "$OS" = Linux ]; then
  if command -v setcap >/dev/null 2>&1; then
    use_setcap=1
  elif [ "$allow_setuid" != 1 ]; then
    echo "setcap is missing. Install libcap2-bin (Debian/Ubuntu) or libcap (Fedora/Arch), then rerun sudo ./install.sh." >&2
    echo "To explicitly allow setuid root instead, run sudo ./install.sh --allow-setuid." >&2
    exit 1
  fi
fi

SRC_BINARY=""
TMP_DIR=""
cleanup() {
  if [ -n "$TMP_DIR" ] && [ -d "$TMP_DIR" ]; then
    rm -rf "$TMP_DIR"
  fi
}
trap cleanup EXIT INT TERM

if [ -f "./$BINARY" ] && [ -z "$VERSION" ]; then
  SRC_BINARY="./$BINARY"
else
  if ! command -v curl >/dev/null 2>&1; then
    echo "Error: curl is required to download $BINARY" >&2
    exit 1
  fi
  if ! command -v tar >/dev/null 2>&1; then
    echo "Error: tar is required to extract $BINARY" >&2
    exit 1
  fi

  case "$OS" in
    Linux)  GOOS="linux" ;;
    Darwin) GOOS="darwin" ;;
    *)
      echo "Error: Unsupported OS '$OS'" >&2
      exit 1
      ;;
  esac

  ARCH="$(uname -m)"
  case "$ARCH" in
    x86_64|amd64)  GOARCH="amd64" ;;
    aarch64|arm64) GOARCH="arm64" ;;
    *)
      echo "Error: Unsupported architecture '$ARCH'" >&2
      exit 1
      ;;
  esac

  if [ "$GOOS" = "darwin" ] && [ "$GOARCH" = "amd64" ] && [ -z "$VERSION" ]; then
    echo "Error: Pre-built binaries are not provided for macOS Intel (darwin/amd64). Build from source or specify an older MPING_VERSION." >&2
    exit 1
  fi

  if [ -z "$VERSION" ]; then
    echo "Fetching latest release version..."
    LATEST_URL="$(curl -fsSLI -o /dev/null -w '%{url_effective}' "https://github.com/$REPO/releases/latest")"
    VERSION="${LATEST_URL##*/}"
    case "$VERSION" in
      v*) ;;
      *)
        echo "Error: Failed to determine latest version (got '$VERSION')" >&2
        exit 1
        ;;
    esac
  fi

  ARCHIVE="mping-${VERSION}-${GOOS}-${GOARCH}.tar.gz"
  URL="https://github.com/$REPO/releases/download/${VERSION}/${ARCHIVE}"

  TMP_DIR="$(mktemp -d)"
  echo "Downloading $URL..."
  curl -fsSL "$URL" -o "$TMP_DIR/$ARCHIVE"
  tar -xzf "$TMP_DIR/$ARCHIVE" -C "$TMP_DIR"

  if [ ! -f "$TMP_DIR/$BINARY" ]; then
    echo "Error: $BINARY not found in downloaded archive" >&2
    exit 1
  fi
  SRC_BINARY="$TMP_DIR/$BINARY"
fi

echo "Installing $BINARY to $INSTALL_DIR..."
[ -d "$INSTALL_DIR" ] || mkdir -p "$INSTALL_DIR"
cp "$SRC_BINARY" "$INSTALL_DIR/$BINARY"
chmod 755 "$INSTALL_DIR/$BINARY"

case "$OS" in
  Linux)
    if [ "$use_setcap" = 1 ]; then
      echo "Setting CAP_NET_RAW capability..."
      setcap cap_net_raw+ep "$INSTALL_DIR/$BINARY"
    else
      echo "Setting setuid bit as requested..."
      chown root "$INSTALL_DIR/$BINARY"
      chmod u+s "$INSTALL_DIR/$BINARY"
    fi
    ;;
  Darwin)
    echo "Setting setuid bit (macOS)..."
    chown root "$INSTALL_DIR/$BINARY"
    chmod u+s "$INSTALL_DIR/$BINARY"
    echo "Code signing (macOS requires valid signature for setuid binaries)..."
    codesign --sign - --force "$INSTALL_DIR/$BINARY"
    ;;
  *)
    echo "Warning: Unsupported OS '$OS'. You may need to manually grant CAP_NET_RAW or set setuid."
    ;;
esac

echo "Done! You can now run: $BINARY"

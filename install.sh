#!/bin/sh
set -eu

REPO="${MPING_REPO:-nagayon-935/mping}"
INSTALL_DIR="${INSTALL_DIR:-/usr/local/bin}"
BINARY="mping"
VERSION="${MPING_VERSION:-}"
allow_setuid=${MPING_ALLOW_SETUID:-0}

# completion_hint SHELL REASON tells the user how to enable completion by hand.
completion_hint() {
  echo "Tab completion was not set up automatically: $2."
  case "$1" in
    bash|zsh)
      echo "To enable it, add this line to your $1 startup file:"
      echo "  eval \"\$(${BINARY} completion $1)\""
      ;;
    *) echo "To enable it, see: https://github.com/${REPO}/blob/main/guide/en/usage.md#shell-completion" ;;
  esac
}

# as_user COMMAND... runs COMMAND as the user who invoked sudo, so that their
# files are never read or written as root. stdin is closed because under
# `curl ... | sudo sh` it is the rest of this script.
as_user() {
  sudo -H -u "$SUDO_USER" -- "$@" </dev/null
}

# login_shell USER prints the login shell of USER ($SHELL may be root's here).
login_shell() {
  if [ "$OS" = Darwin ]; then
    dscl . -read "/Users/$1" UserShell 2>/dev/null | sed -n 's/^UserShell: //p'
  else
    getent passwd "$1" 2>/dev/null | cut -d: -f7
  fi
}

# enable_completion adds the completion setup, once, to the shell startup file
# of the user who ran sudo. It never makes the installation fail.
enable_completion() {
  [ -z "${MPING_NO_COMPLETION:-}" ] || return 0
  if [ -z "${SUDO_USER:-}" ] || [ "$SUDO_USER" = root ]; then
    shell="${SHELL:-}"
    completion_hint "${shell##*/}" "not run through sudo by a regular user"
    return 0
  fi
  shell="$(login_shell "$SUDO_USER")" || shell=""
  shell="${shell##*/}"
  case "$shell" in
    zsh)
      # zsh reads ~/.zshenv here, which is where ZDOTDIR is normally set.
      rc="$(as_user zsh -c 'printf "%s\n" "${ZDOTDIR:-$HOME}/.zshrc"' 2>/dev/null | tail -n 1)" || rc=""
      ;;
    bash)
      rc="$(as_user sh -c 'printf "%s\n" "$HOME"' 2>/dev/null)" || rc=""
      if [ -n "$rc" ] && [ "$OS" = Darwin ]; then
        # Terminals start login shells here. Creating .bash_profile would
        # stop bash from reading an existing .profile, so only append.
        rc="$rc/.bash_profile"
        if ! as_user test -e "$rc"; then
          completion_hint "$shell" "$rc does not exist"
          return 0
        fi
      elif [ -n "$rc" ]; then
        rc="$rc/.bashrc"
      fi
      ;;
    *)
      completion_hint "$shell" "unsupported shell '${shell}'"
      return 0
      ;;
  esac
  if [ -z "$rc" ]; then
    completion_hint "$shell" "cannot find the startup file of $SUDO_USER"
    return 0
  fi
  if as_user grep -q "^[^#]*${BINARY} completion" "$rc" 2>/dev/null; then
    echo "Tab completion is already set up in $rc"
    return 0
  fi
  if as_user test -L "$rc"; then
    completion_hint "$shell" "$rc is a symbolic link"
    return 0
  fi
  init=""
  if [ "$shell" = zsh ]; then
    init='  (( $+functions[compdef] )) || { autoload -Uz compinit && compinit -i; }
'
  fi
  block="
# ${BINARY} tab completion
if command -v ${BINARY} >/dev/null 2>&1; then
${init}  eval \"\$(${BINARY} completion ${shell})\"
fi"
  if ! as_user sh -c 'printf "%s\n" "$1" >>"$2"' sh "$block" "$rc" 2>/dev/null; then
    completion_hint "$shell" "cannot write to $rc"
    return 0
  fi
  echo "Enabled tab completion for ${shell} in $rc (open a new terminal to use it)"
}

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
enable_completion

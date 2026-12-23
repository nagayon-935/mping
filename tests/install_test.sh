#!/bin/sh
# Exercise the Linux installer with simulated privilege and file operations.
set -eu
unset SUDO_USER MPING_NO_COMPLETION ZDOTDIR
installer=$(cd "$(dirname "$0")/.." && pwd)/install.sh
scratch=$(mktemp -d)
trap 'rm -rf "$scratch"' EXIT
cd "$scratch"
mkdir bin dest
touch mping
printf '#!/bin/sh\necho 0\n' >bin/id
printf '#!/bin/sh\necho Linux\n' >bin/uname
for tool in cp chmod chown setcap; do
  printf '#!/bin/sh\necho "%s $*" >>calls\n' "$tool" >"bin/$tool"
done
chmod +x bin/*
mv bin/setcap setcap
while read -r capability opt flag expected; do
  : >calls
  [ "$capability" = present ] && cp setcap bin/setcap
  set --
  [ "$flag" = yes ] && set -- --allow-setuid
  status=0
  PATH="$scratch/bin" INSTALL_DIR=dest MPING_ALLOW_SETUID="$opt" /bin/sh "$installer" "$@" >output 2>&1 || status=$?
  case $expected in
    reject)
      if [ "$status" = 0 ] || [ -s calls ]; then
        echo "expected refusal before installation (setcap=$capability opt=$opt flag=$flag)" >&2
        exit 1
      fi
      for hint in libcap2-bin libcap './install.sh'; do grep -Fw "$hint" output >/dev/null; done
      ;;
    setuid)
      [ "$status" = 0 ]
      grep -Fx 'chown root dest/mping' calls >/dev/null
      grep -Fx 'chmod u+s dest/mping' calls >/dev/null
      ;;
    setcap)
      [ "$status" = 0 ]
      grep -Fx 'setcap cap_net_raw+ep dest/mping' calls >/dev/null
      if grep -F 'chmod u+s' calls >/dev/null; then exit 1; fi
      ;;
  esac
  rm -f bin/setcap
done <<'CASES'
missing 0 no reject
missing yes no reject
missing 1 no setuid
missing 0 yes setuid
present 0 no setcap
present 1 yes setcap
CASES

# Exercise remote download path when ./mping is absent (latest and pinned version).
rm -f mping
cp setcap bin/setcap
cat >bin/uname <<'EOF'
#!/bin/sh
case "${1:-}" in
  -m) echo x86_64 ;;
  *)  echo Linux ;;
esac
EOF
cat >bin/mktemp <<'EOF'
#!/bin/sh
dir="$PWD/tmp_dl"
/bin/mkdir -p "$dir"
echo "$dir"
EOF
cat >bin/rm <<'EOF'
#!/bin/sh
/bin/rm "$@"
EOF
cat >bin/curl <<'EOF'
#!/bin/sh
echo "curl $*" >>calls
prev=""
out=""
for arg in "$@"; do
  if [ "$prev" = "-o" ]; then
    out="$arg"
    prev=""
    continue
  fi
  case "$arg" in
    -o) prev="-o" ;;
    *releases/latest)
      echo "https://github.com/nagayon-935/mping/releases/tag/v0.7.7"
      exit 0
      ;;
  esac
done
if [ -n "$out" ]; then
  printf 'fake-archive' >"$out"
fi
EOF
cat >bin/tar <<'EOF'
#!/bin/sh
echo "tar $*" >>calls
prev=""
dest=""
for arg in "$@"; do
  if [ "$prev" = "-C" ]; then
    dest="$arg"
    prev=""
    continue
  fi
  [ "$arg" = "-C" ] && prev="-C"
done
printf 'fake-binary' >"$dest/mping"
EOF
chmod +x bin/uname bin/mktemp bin/rm bin/curl bin/tar

# 1) Latest release auto-detection
: >calls
PATH="$scratch/bin" INSTALL_DIR=dest /bin/sh "$installer" >output 2>&1
grep -F 'https://github.com/nagayon-935/mping/releases/latest' calls >/dev/null
grep -F 'https://github.com/nagayon-935/mping/releases/download/v0.7.7/mping-v0.7.7-linux-amd64.tar.gz' calls >/dev/null
grep -Fx 'setcap cap_net_raw+ep dest/mping' calls >/dev/null

# 2) Explicit MPING_VERSION skips /releases/latest lookup
: >calls
PATH="$scratch/bin" INSTALL_DIR=dest MPING_VERSION=v0.7.5 /bin/sh "$installer" >output 2>&1
if grep -F 'releases/latest' calls >/dev/null; then
  echo "expected MPING_VERSION to skip latest lookup" >&2
  exit 1
fi
grep -F 'https://github.com/nagayon-935/mping/releases/download/v0.7.5/mping-v0.7.5-linux-amd64.tar.gz' calls >/dev/null
grep -Fx 'setcap cap_net_raw+ep dest/mping' calls >/dev/null

# 3) Darwin amd64 rejects latest download, allows pinned older MPING_VERSION
cat >bin/uname <<'EOF'
#!/bin/sh
case "${1:-}" in
  -m) echo x86_64 ;;
  *)  echo Darwin ;;
esac
EOF
printf '#!/bin/sh\necho "codesign $*" >>calls\n' >bin/codesign
chmod +x bin/uname bin/codesign

: >calls
status=0
PATH="$scratch/bin" INSTALL_DIR=dest /bin/sh "$installer" >output 2>&1 || status=$?
if [ "$status" = 0 ] || [ -s calls ]; then
  echo "expected refusal for darwin/amd64 latest download" >&2
  exit 1
fi
grep -F 'darwin/amd64' output >/dev/null

: >calls
PATH="$scratch/bin" INSTALL_DIR=dest MPING_VERSION=v0.7.10 /bin/sh "$installer" >output 2>&1
grep -F 'https://github.com/nagayon-935/mping/releases/download/v0.7.10/mping-v0.7.10-darwin-amd64.tar.gz' calls >/dev/null
grep -Fx 'codesign --sign - --force dest/mping' calls >/dev/null
grep -F 'Tab completion was not set up automatically: not run through sudo' output >/dev/null

# Tab completion: the installer edits the startup file of the user behind sudo.
# mping is stubbed to print a marker instead of a completion script, and sudo
# to switch HOME as the real one does with -H.
mkdir stubs
cp bin/chown bin/setcap bin/codesign stubs/
printf '#!/bin/sh\necho "MPING_LOADED=$2"\n' >mping
printf '#!/bin/sh\necho 0\n' >stubs/id
printf '#!/bin/sh\necho "$FAKE_OS"\n' >stubs/uname
printf '#!/bin/sh\necho "UserShell: /bin/$FAKE_SHELL"\n' >stubs/dscl
printf '#!/bin/sh\necho "$2:x:501:20::/home/$2:/bin/$FAKE_SHELL"\n' >stubs/getent
cat >stubs/sudo <<'EOF'
#!/bin/sh
[ "$1 $2 $3 $4" = '-H -u alice --' ] || exit 1
shift 4
cat >/dev/null # the real sudo may consume stdin too
HOME="$FAKE_HOME" exec "$@"
EOF
chmod +x stubs/* mping

fail() {
  echo "$1" >&2
  cat output >&2
  exit 1
}
# install_as OS SHELL runs the installer as `sudo ./install.sh` by alice, or as
# `curl ... | sudo sh` if piped is "--". HOME and SHELL are root's, and must
# not be used.
piped=
install_as() {
  env HOME="$scratch/roothome" SHELL=/bin/rootsh SUDO_USER=alice FAKE_HOME="$scratch/home" \
    FAKE_OS="$1" FAKE_SHELL="$2" PATH="$scratch/stubs:$PATH" INSTALL_DIR="$scratch/dest" \
    /bin/sh ${piped:+-s} "${piped:-$installer}" <"$installer" >output 2>&1 || fail "$1 $2: install failed"
  grep -F 'Done!' output >/dev/null || fail "$1 $2: install did not finish"
  [ ! -e roothome ] || fail "$1 $2: root's home was used"
}
# new_home RC starts a fresh home; RC gets content without a final newline.
new_home() {
  rm -rf home
  mkdir home
  printf 'alias a=b' >"home/$1"
}
expect_untouched() {
  [ "$(cat "home/$1")" = 'alias a=b' ] || fail "$1 was changed"
  grep -F "$2" output >/dev/null || fail "output lacks: $2"
}

while read -r os shell rc piped; do
  command -v "$shell" >/dev/null 2>&1 || continue
  new_home "$rc"
  install_as "$os" "$shell"
  grep -F "Enabled tab completion for $shell in $scratch/home/$rc" output >/dev/null || fail "$os $shell: not enabled"
  [ "$(head -n 1 "home/$rc")" = 'alias a=b' ] || fail "$os $shell: existing content changed"
  loaded=$(env HOME="$scratch/home" PATH="$scratch/dest:$PATH" TERM=dumb \
    "$shell" -c '. "$1"; echo "$MPING_LOADED"' "$shell" "$scratch/home/$rc" </dev/null)
  [ "$loaded" = "$shell" ] || fail "$os $shell: $rc does not load completion"
  cp "home/$rc" first
  install_as "$os" "$shell"
  grep -F 'already set up' output >/dev/null || fail "$os $shell: second run not detected"
  cmp -s first "home/$rc" || fail "$os $shell: second run changed $rc"
done <<'CASES'
Darwin zsh .zshrc
Linux zsh .zshrc
Linux bash .bashrc
Darwin bash .bash_profile
Linux bash .bashrc --
CASES
piped=

if command -v zsh >/dev/null 2>&1; then
  new_home .zshenv
  mkdir home/zdot
  echo 'ZDOTDIR=$HOME/zdot' >home/.zshenv
  install_as Linux zsh
  grep -F 'mping completion zsh' home/zdot/.zshrc >/dev/null || fail "ZDOTDIR from .zshenv ignored"

  new_home dotfile
  ln -s dotfile home/.zshrc
  install_as Linux zsh
  expect_untouched dotfile 'symbolic link'
fi

new_home .bashrc
echo ' # eval "$(mping completion bash)"' >>home/.bashrc
install_as Linux bash
grep -F 'Enabled tab completion' output >/dev/null || fail "a commented-out setup was taken as enabled"

new_home .bashrc
install_as Linux fish
expect_untouched .bashrc 'unsupported shell'
export MPING_NO_COMPLETION=1
install_as Linux bash
expect_untouched .bashrc 'Done!'
if grep -i completion output >/dev/null; then fail "opt-out mentioned completion"; fi
unset MPING_NO_COMPLETION
if [ "$(id -u)" -ne 0 ]; then
  chmod 400 home/.bashrc
  install_as Linux bash
  expect_untouched .bashrc 'cannot write'
fi

rm -rf home
mkdir home
install_as Darwin bash
[ ! -e home/.bash_profile ] || fail ".bash_profile was created"
grep -F 'does not exist' output >/dev/null || fail "missing .bash_profile not reported"

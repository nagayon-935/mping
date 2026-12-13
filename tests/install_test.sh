#!/bin/sh
# Exercise the Linux installer with simulated privilege and file operations.
set -eu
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

#!/bin/sh
# Build the independent Spotify plugin and its pinned Connect receiver.
set -eu
if [ "${SPOTIFY_LEGACY:-0}" != 1 ]; then
 exec "$(dirname -- "$0")/build-spotify-local.sh"
fi
ROOT=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
SRC=${LIBRESPOT_SRC:-"$ROOT/deps/librespot"}
OUT=${SPOTIFY_OUT:-"$ROOT/bin/plugins/spotify"}
PIN=d36f9f1907e8cc9d68a93f8ebc6b627b1bf7267d
ZIG=${ZIG:-zig}
export ZIG
if [ ! -d "$SRC/.git" ]; then
 mkdir -p "$(dirname "$SRC")"
 git clone --depth 1 --branch v0.8.0 https://github.com/librespot-org/librespot.git "$SRC"
fi
[ "$(git -C "$SRC" rev-parse HEAD)" = "$PIN" ] || { echo 'librespot must be pinned to v0.8.0 commit' >&2; exit 1; }
[ -z "$(git -C "$SRC" status --porcelain --untracked-files=no)" ] || { echo 'librespot source has local changes' >&2; exit 1; }
BUILD_TMP=$(mktemp -d "${TMPDIR:-/tmp}/goy-spotify.XXXXXX")
PATCH="$ROOT/patches/librespot-goy.patch"
git -C "$SRC" apply --check "$PATCH"
git -C "$SRC" apply "$PATCH"
trap 'git -C "$SRC" apply -R "$PATCH"; rm -rf "$BUILD_TMP"' EXIT HUP INT TERM
cat > "$BUILD_TMP/cc" <<'PY'
#!/usr/bin/env python3
import os, shlex, shutil, subprocess, sys
zig = shutil.which(os.environ['ZIG'])
if not zig:
    raise SystemExit('Zig compiler not found')
fix = '-Wl,--fix-cortex-a53-843419'
args = [arg for arg in sys.argv[1:] if not arg.startswith('--target=') and arg != fix]
command = [zig, 'cc', '-target', 'aarch64-linux-gnu.2.30'] + args
if fix not in sys.argv[1:]:
    os.execv(zig, command)
# Zig's CC argument parser rejects Rust 1.98+'s A53 erratum flag.
# Retain the correction: obtain Zig's exact final LLD invocation, then
# relink through its bundled LLD with the flag. Never drop the correction.
result = subprocess.run(command + ['-v'], stderr=subprocess.PIPE, text=True)
if result.returncode:
    sys.stderr.write(result.stderr)
    raise SystemExit(result.returncode)
lines = [line for line in result.stderr.splitlines() if line.startswith('ld.lld ') and ' -r ' not in line]
if len(lines) != 1:
    raise SystemExit('Cannot obtain final LLD command; refusing an uncorrected ARM64 binary')
subprocess.run([zig, 'ld.lld', '--fix-cortex-a53-843419'] + shlex.split(lines[0])[1:], check=True)

PY
cat > "$BUILD_TMP/ar" <<'PYAR'
#!/usr/bin/env python3
import os, shutil, sys
zig = shutil.which(os.environ['ZIG'])
if not zig:
    raise SystemExit('Zig compiler not found')
os.execv(zig, [zig, 'ar'] + sys.argv[1:])
PYAR
chmod +x "$BUILD_TMP/cc" "$BUILD_TMP/ar"
export AR_aarch64_unknown_linux_gnu="$BUILD_TMP/ar"
export CARGO_TARGET_AARCH64_UNKNOWN_LINUX_GNU_LINKER="$BUILD_TMP/cc"
export CC_aarch64_unknown_linux_gnu="$BUILD_TMP/cc"
export CARGO_TARGET_DIR=${CARGO_TARGET_DIR:-"$SRC/target"}
(cd "$SRC" && cargo build --locked --release --target aarch64-unknown-linux-gnu --no-default-features --features rustls-tls-webpki-roots,with-libmdns --bin librespot)
mkdir -p "$OUT"
(cd "$ROOT" && GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o "$OUT/spotify" .)
cp "$CARGO_TARGET_DIR/aarch64-unknown-linux-gnu/release/librespot" "$OUT/librespot"
cp "$SRC/LICENSE" "$OUT/LICENSE.librespot"
cp "$PATCH" "$OUT/librespot-goy.patch"
cp "$ROOT/plugin.json" "$ROOT/publisher.json" "$ROOT/LICENSE" "$OUT/"
printf '%s\n' "$PIN" > "$OUT/LIBRESPOT_COMMIT"
# Do not install on a speaker or publish the OAuth callback as a build side effect.
printf 'Plugin package: %s\nHosted callback: %s\n' "$OUT" "$ROOT/internal/tunnel/callback.html"

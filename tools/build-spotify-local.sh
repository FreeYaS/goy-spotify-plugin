#!/bin/sh
# Independent local Soloist plugin. Official Spotify executable is downloaded
# by the speaker, never bundled or redistributed by this build.
set -eu
ROOT=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
PKGS=${SPOTIFY_RUNTIME_PACKAGES:-"$ROOT/deps/spotify-runtime"}
OUT=${SPOTIFY_OUT:-"$ROOT/bin/plugins/spotify"}
if [ ! -f "$PKGS/runtime-packages.json" ]; then
 python3 "$ROOT/tools/prepare-spotify-runtime.py" --out "$PKGS"
fi
BUILD_TMP=$(mktemp -d "${TMPDIR:-/tmp}/goy-soloist.XXXXXX")
trap 'rm -rf "$BUILD_TMP"' EXIT HUP INT TERM
(cd "$ROOT" && go run ./tools/spotify-runtime "$PKGS/runtime" "$BUILD_TMP/runtime")
mkdir -p "$OUT"
python3 - "$PKGS" "$BUILD_TMP/runtime" "$OUT" <<'PY'
from pathlib import Path
import hashlib,json,sys,tarfile
packages,root,out=map(Path,sys.argv[1:]);licenses=root/'licenses';licenses.mkdir()
for file in (packages/'runtime/usr/share/doc').glob('*/copyright'):
 if file.is_file():(licenses/(file.parent.name+'.txt')).write_bytes(file.read_bytes())
(licenses/'packages.json').write_bytes((packages/'runtime-packages.json').read_bytes())
with tarfile.open(out/'runtime.tar.gz','w:gz') as archive:
 for file in sorted(root.rglob('*')):
  if file.is_file():archive.add(file,arcname=file.relative_to(root).as_posix())
(out/'runtime.json').write_text(json.dumps({'sha256':hashlib.sha256((out/'runtime.tar.gz').read_bytes()).hexdigest(),'architecture':'linux-arm64','format':1})+'\n')
PY
(cd "$ROOT" && GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o "$OUT/spotify" .)
cp "$ROOT/plugin.json" "$ROOT/publisher.json" "$ROOT/LICENSE" "$OUT/"
printf 'Local Soloist plugin package: %s\n' "$OUT"

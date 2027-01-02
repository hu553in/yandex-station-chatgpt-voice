#!/bin/sh
set -eu
cd "$(CDPATH='' cd -- "$(dirname -- "$0")/.." && pwd)"

case "$PWD" in *[[:space:]]*)
  echo 'Build path must not contain whitespace (Opus/libtool limitation).' >&2
  exit 2
  ;;
esac

GO=${GO:-go}
UV=${UV:-uv}
PYTHON=${PYTHON:-python3}
JOBS=${JOBS:-2}
MAKE=${MAKE:-make}
if [ "$#" -gt 0 ]; then
  echo 'Usage: sh tools/build-arm.sh' >&2
  exit 2
fi
case "$JOBS" in '' | *[!0-9]*)
  echo 'JOBS must be an integer from 1 to 32.' >&2
  exit 2
  ;;
esac
[ "$JOBS" -ge 1 ] && [ "$JOBS" -le 32 ] || {
  echo 'JOBS must be from 1 to 32.' >&2
  exit 2
}
for tool in "$GO" "$UV" "$PYTHON" "$MAKE" pkg-config curl tar; do
  command -v "$tool" >/dev/null || {
    echo "Required command missing: $tool" >&2
    exit 1
  }
done

OPUS_VERSION=1.6.1
OPUS_SHA256=6ffcb593207be92584df15b32466ed64bbec99109f007c82205f0194572411a1

cache="$PWD/.cache/arm-opus"
prefix="$cache/install"
archive="$cache/opus-$OPUS_VERSION.tar.gz"
arm_venv="$PWD/.cache/arm-venv"
mkdir -p "$cache"
work=$(mktemp -d "$cache/work.XXXXXX")
output=
trap 'rm -rf "$work"; if [ -n "$output" ]; then rm -f "$output"; fi' EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

UV_PROJECT_ENVIRONMENT="$arm_venv" "$UV" sync --locked --only-group arm
arm_python="$arm_venv/bin/python"
ZIG_VERSION=$("$arm_python" -m ziglang version)
[ -n "$ZIG_VERSION" ] || {
  echo 'Failed to determine Zig version.' >&2
  exit 1
}

for compiler in cc ar ranlib; do
  wrapper="$PWD/.cache/arm-$compiler"
  case "$compiler" in cc) flags=' -target arm-linux-gnueabihf.2.30 -mcpu=cortex_a7' ;; *) flags= ;; esac
  printf '#!/bin/sh\nexec "%s" -m ziglang %s%s "$@"\n' "$arm_python" "$compiler" "$flags" >"$wrapper"
  chmod 755 "$wrapper"
done

verify_opus_archive() {
  "$PYTHON" -c 'import hashlib, pathlib, sys; path = pathlib.Path(sys.argv[1]); actual = hashlib.sha256(path.read_bytes()).hexdigest(); sys.exit(0 if actual == sys.argv[2] else f"Opus archive checksum mismatch for {path}.")' "$1" "$OPUS_SHA256"
}

# The absolute prefix is embedded in opus.pc; a moved cache must be rebuilt.
key="zig=$ZIG_VERSION target=arm-linux-gnueabihf.2.30 cpu=cortex_a7 opus=$OPUS_SHA256 static,no-extra,no-doc,no-intrinsics,no-rtcd,no-asm prefix=$prefix"
if [ ! -f "$prefix/.build-key" ] || [ "$(cat "$prefix/.build-key")" != "$key" ] ||
  [ ! -f "$prefix/lib/libopus.a" ] || [ ! -f "$prefix/include/opus/opus.h" ] || [ ! -f "$prefix/lib/pkgconfig/opus.pc" ]; then
  if [ ! -f "$archive" ]; then
    curl --fail --location --proto '=https' --proto-redir '=https' --tlsv1.2 \
      --output "$work/opus.tar.gz" "https://downloads.xiph.org/releases/opus/opus-$OPUS_VERSION.tar.gz"
    verify_opus_archive "$work/opus.tar.gz"
    mv "$work/opus.tar.gz" "$archive"
  else
    verify_opus_archive "$archive"
  fi
  tar -xzf "$archive" -C "$work"
  rm -rf "$prefix"
  (
    cd "$work/opus-$OPUS_VERSION"
    CC="$OLDPWD/.cache/arm-cc" AR="$OLDPWD/.cache/arm-ar" RANLIB="$OLDPWD/.cache/arm-ranlib" \
      ./configure --host=arm-linux-gnueabihf --prefix="$prefix" \
      --disable-shared --enable-static --disable-extra-programs --disable-doc \
      --disable-intrinsics --disable-rtcd --disable-asm
    "$MAKE" -j "$JOBS"
    "$MAKE" install
  )
  printf '%s\n' "$key" >"$prefix/.build-key"
fi

export PKG_CONFIG_LIBDIR="$prefix/lib/pkgconfig" PKG_CONFIG_PATH='' PKG_CONFIG_SYSROOT_DIR=''
[ "$(pkg-config --modversion opus)" = "$OPUS_VERSION" ] || {
  echo 'ARM Opus cache version mismatch.' >&2
  exit 1
}
mkdir -p build
output=$(mktemp "$PWD/build/.yandex-station-chatgpt-voice.XXXXXX")
CGO_ENABLED=1 GOOS=linux GOARCH=arm GOARM=7 CC="$PWD/.cache/arm-cc" \
  CGO_CFLAGS="$(pkg-config --cflags opus)" CGO_LDFLAGS="$(pkg-config --static --libs opus)" \
  "$GO" build -mod=readonly -tags=nolibopusfile -trimpath -buildvcs=false \
  -ldflags='-s -w' -o "$output" ./cmd/yandex-station-chatgpt-voice
mv -f "$output" build/yandex-station-chatgpt-voice
output=
printf '%s\n' 'Built build/yandex-station-chatgpt-voice for Linux ARMv7.'

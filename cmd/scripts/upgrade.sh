#!/bin/sh
# Shipped inside the binary and run by `teldrive upgrade`. Downloads the latest release,
# checks it against the published checksums, swaps it in and keeps one previous binary.
# Expects BDRIVE_BIN, BDRIVE_VERSION, BDRIVE_OS and BDRIVE_ARCH.
set -eu

releases="https://github.com/BenjiThatFoxGuy/bdrive/releases"
bin="$BDRIVE_BIN"
dir=$(dirname "$bin")

die() {
    echo "upgrade: $*" >&2
    exit 1
}

url=$(curl -fsSL -o /dev/null -w '%{url_effective}' "$releases/latest") || die "could not reach $releases"
tag=${url##*/tag/}
[ "$tag" != "$url" ] || die "could not work out the latest release from $url"

case "$BDRIVE_VERSION" in
"$tag" | "$tag"-*)
    echo "Nothing to do: running $BDRIVE_VERSION, latest release is $tag."
    exit 0
    ;;
esac

# Clear anything an interrupted run left behind, then work next to the binary.
rm -rf "$dir"/.bdrive-upgrade.*
work=$(mktemp -d "$dir/.bdrive-upgrade.XXXXXX") || die "cannot write to $dir (try with sudo)"
trap 'rm -rf "$work"' EXIT
trap 'exit 1' INT TERM

asset="bdrive-$tag-$BDRIVE_OS-$BDRIVE_ARCH.tar.gz"
echo "Downloading $asset..."
curl -fsSL -o "$work/$asset" "$releases/download/$tag/$asset" || die "download failed"
curl -fsSL -o "$work/checksums" "$releases/download/$tag/bdrive_checksums.txt" || die "checksum download failed"

want=$(awk -v f="$asset" '$2 == f { print $1 }' "$work/checksums")
if command -v sha256sum >/dev/null 2>&1; then
    got=$(sha256sum "$work/$asset" | awk '{ print $1 }')
else
    got=$(shasum -a 256 "$work/$asset" | awk '{ print $1 }')
fi
[ -n "$want" ] && [ "$want" = "$got" ] || die "checksum mismatch for $asset"

tar -xzf "$work/$asset" -C "$work" teldrive
chmod 755 "$work/teldrive"
"$work/teldrive" version >/dev/null || die "the downloaded binary does not run here"

# Copy first, so the binary is never missing; each upgrade overwrites the one kept copy.
cp -p "$bin" "$work/previous"
mv -f "$work/previous" "$bin.previous"
mv -f "$work/teldrive" "$bin"

echo "Installed $tag. Restart BDrive to use it."

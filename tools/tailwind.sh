#!/bin/sh
# Runs the pinned Tailwind CSS standalone CLI, downloading it into var/bin on first use.
# Usage: tools/tailwind.sh <tailwindcss arguments>
set -eu

VERSION=4.3.5

root=$(git rev-parse --show-toplevel)
case "$(uname -s)-$(uname -m)" in
Darwin-arm64) asset=macos-arm64 sum=f3f4f5d1727e2b693b8f1c9a1492b5dd87008c86ea286bee1589cb458e6235fc ;;
Darwin-x86_64) asset=macos-x64 sum=a63702686a3ed048b3135d84a73be49ea9d47f880c9b20e54b3ef60934ad8cdf ;;
Linux-x86_64) asset=linux-x64 sum=e47695cee3f0d90623a91f3939b08bdee610eb5ad99340adff9d4145b284d6cc ;;
Linux-aarch64 | Linux-arm64) asset=linux-arm64 sum=ffcd0d21dbd7c605dc12743ff0c0b47debc963c86b399674084c1c8f2c96ecad ;;
*) echo "tailwind.sh: unsupported platform $(uname -s)-$(uname -m)" >&2; exit 1 ;;
esac

bin="$root/var/bin/tailwindcss-$VERSION-$asset"
if [ ! -x "$bin" ]; then
	mkdir -p "$root/var/bin"
	tmp="$bin.part"
	curl -fsSL -o "$tmp" "https://github.com/tailwindlabs/tailwindcss/releases/download/v$VERSION/tailwindcss-$asset"
	if command -v sha256sum >/dev/null 2>&1; then
		got=$(sha256sum "$tmp" | cut -d' ' -f1)
	else
		got=$(shasum -a 256 "$tmp" | cut -d' ' -f1)
	fi
	if [ "$got" != "$sum" ]; then
		rm -f "$tmp"
		echo "tailwind.sh: sha256 mismatch for tailwindcss-$asset v$VERSION" >&2
		exit 1
	fi
	chmod +x "$tmp"
	mv "$tmp" "$bin"
fi
exec "$bin" "$@"

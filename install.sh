#!/bin/sh
# Installs cluede from a GitHub release:
#
#   curl -fsSL https://github.com/dwisiswant0/cluede/releases/latest/download/install.sh | sh
#
# The repo's install.sh is a template: each release attaches a copy with its
# version filled in (see .goreleaser.yaml in the repo), so a copy installs the
# release it came from. CLUEDE_INSTALL_DIR sets the directory, ~/.local/bin by
# default.

set -eu

version='@VERSION@'
repo='dwisiswant0/cluede'

die() {
	echo "install.sh: $*" >&2
	exit 1
}

download() {
	curl -fsSL --proto '=https' --tlsv1.2 -o "$2" "$1" || die "couldn't download $1"
}

sha256() {
	if command -v sha256sum >/dev/null 2>&1; then
		sha256sum "$1" | cut -d ' ' -f 1
	else
		shasum -a 256 "$1" | cut -d ' ' -f 1
	fi
}

# Everything runs from main, called on the last line, so a download cut short
# runs nothing.
main() {
	case $version in
	@*) die "this is the template; run https://github.com/$repo/releases/latest/download/install.sh" ;;
	esac
	command -v sha256sum >/dev/null 2>&1 || command -v shasum >/dev/null 2>&1 ||
		die "needs sha256sum or shasum to check the download"

	case $(uname -s) in
	Linux) os=linux ;;
	Darwin) os=darwin ;;
	*) die "cluede runs on Linux and macOS, not $(uname -s)" ;;
	esac
	case $(uname -m) in
	x86_64 | amd64) arch=amd64 ;;
	aarch64 | arm64) arch=arm64 ;;
	*) die "no cluede build for $(uname -m)" ;;
	esac
	# A shell under Rosetta reports x86_64 on Apple silicon; install the native
	# build anyway.
	if [ "$os" = darwin ] && [ "$(sysctl -n sysctl.proc_translated 2>/dev/null)" = 1 ]; then
		arch=arm64
	fi

	dir=${CLUEDE_INSTALL_DIR:-$HOME/.local/bin}
	archive="cluede_${version}_${os}_${arch}.tar.gz"
	url="https://github.com/$repo/releases/download/v$version"

	tmp=$(mktemp -d)
	trap 'rm -rf "$tmp"; rm -f "$dir/.cluede.$$"' EXIT
	# dash skips the EXIT trap when a signal kills it, so exit through it.
	trap 'exit 1' HUP INT TERM

	echo "Downloading cluede $version for $os/$arch"
	download "$url/$archive" "$tmp/$archive"
	download "$url/cluede_${version}_checksums.txt" "$tmp/checksums.txt"

	want=$(awk -v name="$archive" '$2 == name { print $1 }' "$tmp/checksums.txt")
	[ -n "$want" ] && [ "$want" = "$(sha256 "$tmp/$archive")" ] ||
		die "$archive doesn't match its checksum"

	tar -xzf "$tmp/$archive" -C "$tmp" cluede

	# Copy next to the target, then rename over it: a running cluede, such as
	# the MCP server Claude Code started, keeps its old file, and Linux refuses
	# to write into a running executable.
	mkdir -p "$dir"
	cp "$tmp/cluede" "$dir/.cluede.$$"
	chmod 0755 "$dir/.cluede.$$"
	mv -f "$dir/.cluede.$$" "$dir/cluede"
	echo "Installed $dir/cluede"

	case ":$PATH:" in
	*":$dir:"*) ;;
	*) echo "Add $dir to your PATH: Claude Code starts cluede from there." >&2 ;;
	esac
}

main

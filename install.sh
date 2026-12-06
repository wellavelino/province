#!/bin/sh
# Installs province from its GitHub releases:
#   curl -fsSL https://raw.githubusercontent.com/wellavelino/province/main/install.sh | sh
# It downloads the archive for this OS and architecture and checksums.txt,
# checks the archive's sha256, and installs the province binary. Nothing else
# is downloaded or sent anywhere.
#
# Environment:
#   PROVINCE_VERSION      a release tag (vX.Y.Z); default the latest release
#   PROVINCE_INSTALL_DIR  where to install; default /usr/local/bin (sudo only
#                         when that directory is not writable)
#   PROVINCE_BASE_URL     for province's own tests only: the releases root to
#                         download from instead of GitHub
set -eu

die() {
	echo "province install: $*" >&2
	exit 1
}

# Everything runs from main, called on the last line, so a download of this
# script cut short (curl … | sh) runs nothing.
main() {
	case $(uname -s) in
	Linux) os=linux ;;
	Darwin) die "macOS is still under development: there is no release build yet" ;;
	*) die "no release build for OS $(uname -s) (Linux only); try: go install github.com/wellavelino/province/cmd/province@latest" ;;
	esac
	case $(uname -m) in
	x86_64 | amd64) arch=amd64 ;;
	aarch64 | arm64) arch=arm64 ;;
	*) die "no release build for architecture $(uname -m) (amd64 and arm64 only); try: go install github.com/wellavelino/province/cmd/province@latest" ;;
	esac

	base=${PROVINCE_BASE_URL:-https://github.com/wellavelino/province/releases}
	version=${PROVINCE_VERSION:-}
	if [ -z "$version" ]; then
		url=$base/latest/download
	else
		case $version in
		v[0-9]*) ;;
		*) die "PROVINCE_VERSION must be a release tag such as v1.2.3, not '$version'" ;;
		esac
		case $version in
		*[!0-9A-Za-z.+-]*) die "PROVINCE_VERSION must be a release tag such as v1.2.3, not '$version'" ;;
		esac
		url=$base/download/$version
	fi

	if command -v curl >/dev/null 2>&1; then
		fetch() { curl -fsSL -o "$2" "$1"; }
	elif command -v wget >/dev/null 2>&1; then
		fetch() { wget -q -O "$2" "$1"; }
	else
		die "needs curl or wget"
	fi
	if command -v sha256sum >/dev/null 2>&1; then
		sha256() { sha256sum "$1" | awk '{print $1}'; }
	elif command -v shasum >/dev/null 2>&1; then
		sha256() { shasum -a 256 "$1" | awk '{print $1}'; }
	else
		die "needs sha256sum or shasum to check the download"
	fi

	tmp=$(mktemp -d)
	cleanup() { rm -rf "$tmp"; }
	trap cleanup EXIT
	trap 'exit 1' HUP INT TERM

	archive=province_${os}_${arch}.tar.gz
	echo "province install: downloading $url/$archive"
	fetch "$url/$archive" "$tmp/$archive" || die "could not download $url/$archive"
	fetch "$url/checksums.txt" "$tmp/checksums.txt" || die "could not download $url/checksums.txt"

	want=$(awk -v f="$archive" '$2 == f { print $1 }' "$tmp/checksums.txt")
	[ -n "$want" ] || die "checksums.txt has no entry for $archive"
	got=$(sha256 "$tmp/$archive")
	[ "$got" = "$want" ] || die "checksum mismatch for $archive: got $got, want $want; nothing installed"

	mkdir "$tmp/x"
	tar -xzf "$tmp/$archive" -C "$tmp/x" province
	[ -f "$tmp/x/province" ] || die "$archive has no province binary"

	dir=${PROVINCE_INSTALL_DIR:-/usr/local/bin}
	mkdir -p "$dir" 2>/dev/null || true
	if [ -d "$dir" ] && [ -w "$dir" ]; then
		install -m 0755 "$tmp/x/province" "$dir/province"
	elif command -v sudo >/dev/null 2>&1; then
		echo "province install: $dir is not writable; using sudo"
		sudo mkdir -p "$dir"
		sudo install -m 0755 "$tmp/x/province" "$dir/province"
	else
		die "$dir is not writable and there is no sudo; set PROVINCE_INSTALL_DIR=\$HOME/.local/bin"
	fi

	echo "province install: installed $dir/province"
	"$dir/province" --version
	case ":$PATH:" in
	*":$dir:"*) ;;
	*) echo "province install: $dir is not on your PATH; add it, e.g. export PATH=\"$dir:\$PATH\"" ;;
	esac
}

main "$@"

#!/usr/bin/env bash
# Builds the artifacts uploaded by .github/workflows/release.yml.
#
# Usage:
#   VERSION=v0.2.0 scripts/release-build.sh [output-dir]
#
# Writes into <output-dir> (default: dist):
#   agent-hub_<version>_linux_{amd64,arm64}
#   agent-node_<version>_{linux_{amd64,arm64},windows_amd64,darwin_{amd64,arm64}}[.exe]
#   agent-cli_<version>_{linux_amd64,windows_amd64,darwin_arm64}[.exe]
#   agent-desktop-<version>-linux-amd64.tar.gz, agent-desktop_<version>_amd64.deb,
#   agent-desktop-<version>-1.x86_64.rpm
#   agent-desktop_<version>_windows_amd64.exe
#   agent-desktop_<version>_darwin_universal.zip
#   SHA256SUMS
#
# The version is injected into every main package as main.version. The desktop
# app is packaged by MyGo v0.11.1 with cross-compilation (pure Go, no cgo):
# verified on linux, it builds the macOS .app, the Windows .exe and the Linux
# .tar.gz/.deb/.rpm without platform-native tooling.
#
# Known limitations, left to a follow-up:
#   - TODO: signing/notarization is out of scope. The macOS .app is unsigned
#     (needs a Developer ID and a macOS runner), the Windows .exe is unsigned
#     (Authenticode), and no .dmg is produced (needs macOS).
#   - TODO: no Windows installer, because it needs NSIS; -skip-installer keeps
#     the build hermetic.
set -euo pipefail

VERSION="${VERSION:?VERSION is required, e.g. v0.2.0}"
VERSION="${VERSION#v}"
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
OUT="${1:-dist}"
mkdir -p "$OUT"
OUT="$(cd "$OUT" && pwd)"

case "$VERSION" in
  *[[:space:]/\\]*) echo "invalid version: $VERSION" >&2; exit 2 ;;
esac

LDFLAGS="-s -w -X main.version=${VERSION}"
ARTIFACTS=()

build_go() {
  local goos="$1" goarch="$2" pkg="$3" name="$4"
  local ext=""
  [[ "$goos" == "windows" ]] && ext=".exe"
  local file="${name}_${VERSION}_${goos}_${goarch}${ext}"
  echo "==> ${name} ${goos}/${goarch}"
  CGO_ENABLED=0 GOOS="$goos" GOARCH="$goarch" \
    go build -trimpath -ldflags "$LDFLAGS" -o "${OUT}/${file}" "./cmd/${pkg}"
  test -s "${OUT}/${file}"
  ARTIFACTS+=("$file")
}

cd "$ROOT"

# Server binaries. agent-hub serves the embedded web/ assets, so no separate
# static artifact is published.
build_go linux amd64 agent-hub agent-hub
build_go linux arm64 agent-hub agent-hub

# Mesh node: every platform the install scripts under deploy/node-install and
# docs/architecture/desktop.md cover.
build_go linux amd64 agent-node agent-node
build_go linux arm64 agent-node agent-node
build_go windows amd64 agent-node agent-node
build_go darwin arm64 agent-node agent-node
build_go darwin amd64 agent-node agent-node

# CLI.
build_go linux amd64 agent-cli agent-cli
build_go windows amd64 agent-cli agent-cli
build_go darwin arm64 agent-cli agent-cli

# agent-desktop is an independent module (always GOWORK=off) packaged with the
# MyGo tool pinned in its go.mod. See cmd/agent-desktop/README.md.
DESKTOP_STAGE="${OUT}/.mygo-desktop"
rm -rf "$DESKTOP_STAGE"
(
  cd "$ROOT/cmd/agent-desktop"
  GOWORK=off MYGO_LDFLAGS="-X main.version=${VERSION}" \
    go tool mygo build \
      -platform linux/amd64,windows/amd64,darwin/universal \
      -version "$VERSION" \
      -skip-dmg -skip-installer \
      -o "$DESKTOP_STAGE"
)

copy_artifact() {
  local src="$1" dst="$2"
  cp "$src" "${OUT}/${dst}"
  test -s "${OUT}/${dst}"
  ARTIFACTS+=("$dst")
}

# MyGo sanitizes Debian/RPM versions (a semver "-rc.1" becomes "~rc.1"), so
# resolve the Linux package names instead of guessing their exact spelling.
pick_one() {
  local pattern="$1" matches=()
  mapfile -t matches < <(compgen -G "${pattern}" || true)
  if [[ "${#matches[@]}" -ne 1 ]]; then
    echo "expected exactly one match for ${pattern}, found ${#matches[@]}" >&2
    exit 1
  fi
  printf '%s\n' "${matches[0]}"
}

DESKTOP_LINUX="${DESKTOP_STAGE}/linux-amd64"
copy_artifact "$(pick_one "${DESKTOP_LINUX}/agent-desktop-*-linux-amd64.tar.gz")" \
  "agent-desktop-${VERSION}-linux-amd64.tar.gz"
copy_artifact "$(pick_one "${DESKTOP_LINUX}/agent-desktop_*_amd64.deb")" \
  "agent-desktop_${VERSION}_amd64.deb"
copy_artifact "$(pick_one "${DESKTOP_LINUX}/agent-desktop-*-1.x86_64.rpm")" \
  "agent-desktop-${VERSION}-1.x86_64.rpm"

copy_artifact "${DESKTOP_STAGE}/windows-amd64/agent-desktop.exe" \
  "agent-desktop_${VERSION}_windows_amd64.exe"

command -v zip >/dev/null 2>&1 || {
  echo "zip is required to archive the macOS .app" >&2
  exit 1
}
(
  cd "${DESKTOP_STAGE}/darwin-universal"
  zip -qry "${OUT}/agent-desktop_${VERSION}_darwin_universal.zip" agent-desktop.app
)
test -s "${OUT}/agent-desktop_${VERSION}_darwin_universal.zip"
ARTIFACTS+=("agent-desktop_${VERSION}_darwin_universal.zip")

rm -rf "$DESKTOP_STAGE"

# Checksums cover exactly the files this script built, so stale files in a
# reused output directory never leak into SHA256SUMS.
(
  cd "$OUT"
  sha256sum -- "${ARTIFACTS[@]}" > SHA256SUMS
)

echo
echo "==> artifacts in ${OUT}"
cat "${OUT}/SHA256SUMS"

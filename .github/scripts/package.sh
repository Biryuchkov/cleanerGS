#!/usr/bin/env bash
# Собирает утилиты (Makefile) и упаковывает их в ./dist:
#   cleanerGS-<версия>-linux-amd64.tar.gz, cleanerGS-<версия>-windows-amd64.zip, SHA256SUMS.txt
# Версия берётся из src/util/VERSION. Запуск из корня репозитория: .github/scripts/package.sh
set -euo pipefail

version="$(tr -d '[:space:]' < src/util/VERSION)"
[[ -n "$version" ]] || { echo "src/util/VERSION пуст" >&2; exit 1; }

make -B all
rm -rf dist && mkdir -p dist

stage="$(mktemp -d)"
trap 'rm -rf "$stage"' EXIT
docs=(README.md CHANGELOG.md env.example.txt)

linux="cleanerGS-${version}-linux-amd64"
mkdir -p "$stage/$linux"
cp cleanerGS cleanerGWC "${docs[@]}" "$stage/$linux/"
cp -r deploy/systemd "$stage/$linux/systemd"
tar -C "$stage" -czf "dist/$linux.tar.gz" "$linux"

win="cleanerGS-${version}-windows-amd64"
mkdir -p "$stage/$win"
cp cleanerGSwin64.exe cleanerGWCwin64.exe "${docs[@]}" "$stage/$win/"
(cd "$stage" && zip -qr "$OLDPWD/dist/$win.zip" "$win")

(cd dist && sha256sum -- * > SHA256SUMS.txt)
echo "Версия $version, артефакты:"
ls -l dist

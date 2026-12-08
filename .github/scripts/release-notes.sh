#!/usr/bin/env bash
# Печатает описание релиза: раздел версии из CHANGELOG.md и таблицу файлов.
# Использование: .github/scripts/release-notes.sh 1.2.0
set -euo pipefail

version="${1:?укажите версию, например 1.2.0}"

notes="$(awk -v v="$version" '
  /^## \[/ { if (found) exit; if (index($0, "## [" v "]") == 1) { found = 1; next } }
  found { print }
' CHANGELOG.md)"

if [[ -z "$(echo "$notes" | tr -d '[:space:]')" ]]; then
  echo "В CHANGELOG.md нет раздела для версии $version" >&2
  exit 1
fi

cat <<NOTES
$notes

---

### Файлы релиза

| Файл | Содержимое |
|---|---|
| \`cleanerGS-${version}-linux-amd64.tar.gz\` | \`cleanerGS\`, \`cleanerGWC\` для Linux x64, документация, шаблон \`env.example.txt\` и юниты systemd (\`systemd/\`) |
| \`cleanerGS-${version}-windows-amd64.zip\` | \`cleanerGSwin64.exe\`, \`cleanerGWCwin64.exe\` для Windows x64, документация и шаблон \`env.example.txt\` |
| \`SHA256SUMS.txt\` | контрольные суммы файлов |

Исходный код доступен как «Source code» (zip, tar.gz) в этом релизе. Описание и параметры — в \`README.md\`.
NOTES

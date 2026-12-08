// Package util - общие функции утилит cleanerGS и cleanerGWC.
package util

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

var badNameRe = regexp.MustCompile(`[\\/:*?"<>|\x00-\x1f]`)

func Logf(format string, a ...any) {
	fmt.Printf("%s %s\n", time.Now().Format("15:04:05"), fmt.Sprintf(format, a...))
}

func Fatalf(format string, a ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", a...)
	os.Exit(1)
}

func FirstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// Esc экранирует сегмент пути URL (включая «+»).
func Esc(s string) string {
	return strings.ReplaceAll(url.PathEscape(s), "+", "%2B")
}

func Truncate(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n])
	}
	return s
}

// LoadEnv читает файл вида KEY='value' (BOM, CRLF, комментарии, export поддерживаются).
func LoadEnv(path string) (map[string]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	env := map[string]string{}
	sc := bufio.NewScanner(f)
	first := true
	for sc.Scan() {
		line := sc.Text()
		if first {
			line = strings.TrimPrefix(line, "\ufeff")
			first = false
		}
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || !strings.Contains(line, "=") {
			continue
		}
		line = strings.TrimSpace(strings.TrimPrefix(line, "export "))
		k, v, _ := strings.Cut(line, "=")
		v = strings.TrimSpace(v)
		if len(v) >= 2 && v[0] == v[len(v)-1] && (v[0] == '\'' || v[0] == '"') {
			v = v[1 : len(v)-1]
		}
		env[strings.TrimSpace(k)] = v
	}
	return env, sc.Err()
}

// ResolveEnvFile ищет файл параметров: как указан, затем рядом с исполняемым файлом.
func ResolveEnvFile(path string) string {
	if _, err := os.Stat(path); err == nil {
		return path
	}
	if exe, err := os.Executable(); err == nil && !filepath.IsAbs(path) {
		if alt := filepath.Join(filepath.Dir(exe), path); fileExists(alt) {
			return alt
		}
	}
	return path
}

func fileExists(p string) bool { _, err := os.Stat(p); return err == nil }

// OverrideFromOS заменяет значения из файла непустыми переменными реального окружения.
// Необязательные переменные, которых может не быть в файле, перечисляются в extra.
func OverrideFromOS(cfg map[string]string, extra ...string) {
	keys := extra
	for k := range cfg {
		keys = append(keys, k)
	}
	for _, k := range keys {
		if v := os.Getenv(k); v != "" {
			cfg[k] = v
		}
	}
}

func SafeFilename(name string) string {
	name = strings.TrimSpace(badNameRe.ReplaceAllString(name, "_"))
	if name == "" || name == "." || name == ".." {
		return "_"
	}
	return name
}

// SaveJSON записывает doc в dir/<name>.json (существующий файл не перезаписывается).
func SaveJSON(dir, name string, doc any, secret bool) (string, error) {
	dirMode, fileMode := os.FileMode(0o755), os.FileMode(0o644)
	if secret {
		dirMode, fileMode = 0o700, 0o600
	}
	if err := os.MkdirAll(dir, dirMode); err != nil {
		return "", err
	}
	base := filepath.Join(dir, SafeFilename(name))
	path := base + ".json"
	if _, err := os.Stat(path); err == nil {
		// файл уже есть (например, одноимённый слой другой рабочей области): не перезаписываем
		stamp := fmt.Sprintf("%s.%s", base, time.Now().Format("20060102-150405"))
		path = stamp + ".json"
		for i := 2; ; i++ {
			if _, err := os.Stat(path); err != nil {
				break
			}
			path = fmt.Sprintf("%s-%d.json", stamp, i)
		}
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(doc); err != nil {
		return "", err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, fileMode)
	if err != nil {
		return "", err
	}
	if _, err := f.Write(buf.Bytes()); err != nil {
		f.Close()
		return "", err
	}
	return path, f.Close()
}

// ParseList разбирает список значений через запятую, точку с запятой, пробел или перевод строки;
// пустые элементы отбрасываются, повторы удаляются, порядок сохраняется.
func ParseList(s string) []string {
	fields := strings.FieldsFunc(s, func(r rune) bool {
		return r == ',' || r == ';' || r == ' ' || r == '\t' || r == '\n' || r == '\r'
	})
	seen := map[string]bool{}
	var out []string
	for _, f := range fields {
		if !seen[f] {
			seen[f] = true
			out = append(out, f)
		}
	}
	return out
}

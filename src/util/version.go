package util

import (
	_ "embed"
	"fmt"
	"runtime"
	"strings"
)

// Версия проекта хранится в файле VERSION (семантическая нумерация MAJOR.MINOR.PATCH)
// и встраивается в оба исполняемых файла.
//
//go:embed VERSION
var versionFile string

// BuildDate задаётся при сборке: -ldflags "-X cleanergs/util.BuildDate=YYYY-MM-DD".
var BuildDate string

// Version возвращает номер версии.
func Version() string {
	if v := strings.TrimSpace(versionFile); v != "" {
		return v
	}
	return "dev"
}

// VersionString возвращает строку для --version и заголовка справки.
func VersionString(program string) string {
	s := fmt.Sprintf("%s версия %s (%s/%s, %s", program, Version(), runtime.GOOS, runtime.GOARCH, runtime.Version())
	if BuildDate != "" {
		s += ", сборка " + BuildDate
	}
	return s + ")"
}

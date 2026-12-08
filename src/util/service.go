package util

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
)

// ParseBool разбирает значение переменной-переключателя: 1, true, yes, y, on, да (без учёта регистра).
func ParseBool(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "1", "true", "yes", "y", "on", "да":
		return true
	}
	return false
}

// ServiceKeys - переменные, которые могут быть заданы в окружении, даже если их нет в env.txt.
var ServiceKeys = []string{"RUNASSERVICE", "LOGFILE", "LOGMAXMB", "WORKDIR"}

// SetupService настраивает рабочий каталог и журнал по переменным RUNASSERVICE, WORKDIR, LOGFILE, LOGMAXMB.
//
//   - WORKDIR - рабочий каталог (там создаются каталоги deleted-*). В режиме службы Windows по
//     умолчанию - каталог программы (у службы Windows он иначе C:\Windows\System32).
//   - LOGFILE - файл журнала вместо стандартного вывода. В режиме службы Windows по умолчанию
//     <каталог программы>\<program>.log. LOGMAXMB (по умолчанию 50, 0 - без ротации) задаёт размер,
//     после которого файл переименовывается в .1, .2, .3.
//
// Возвращает функцию, закрывающую журнал.
func SetupService(program string, cfg map[string]string, service bool) (func(), error) {
	exeDir := ""
	if exe, err := os.Executable(); err == nil {
		exeDir = filepath.Dir(exe)
	}

	workDir := cfg["WORKDIR"]
	if workDir == "" && service && runtime.GOOS == "windows" {
		workDir = exeDir
	}
	if workDir != "" {
		if err := os.Chdir(workDir); err != nil {
			return func() {}, fmt.Errorf("WORKDIR: %w", err)
		}
	}

	logPath := cfg["LOGFILE"]
	if logPath == "" && service && runtime.GOOS == "windows" {
		logPath = filepath.Join(exeDir, program+".log")
	}
	if logPath == "" {
		return func() {}, nil
	}
	maxMB := 50
	if v := strings.TrimSpace(cfg["LOGMAXMB"]); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return func() {}, fmt.Errorf("LOGMAXMB=%q: нужно целое число >= 0", v)
		}
		maxMB = n
	}
	f, err := OpenLogFile(logPath, maxMB)
	if err != nil {
		return func() {}, fmt.Errorf("LOGFILE: %w", err)
	}
	SetLogOutput(f, true)
	return func() { SetLogOutput(os.Stdout, false); f.Close() }, nil
}

// RunProtected выполняет fn и превращает панику в запись в журнале и код 1
// (у службы нет консоли, поэтому стандартный вывод паники теряется).
func RunProtected(fn func() int) (code int) {
	defer func() {
		if r := recover(); r != nil {
			Logf("[ОШИБКА] неожиданная ошибка программы: %v\n%s", r, debug.Stack())
			code = 1
		}
	}()
	return fn()
}

func runtimeIsWindows() bool { return runtime.GOOS == "windows" }

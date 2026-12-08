//go:build !windows

package util

// IsWindowsService всегда false вне Windows.
func IsWindowsService() bool { return false }

// RunAsService вне Windows ничего не делает: под systemd и другими менеджерами служб программа
// работает как обычный процесс (цикл, остановка по SIGTERM), поэтому handled всегда false.
func RunAsService(name string, body func() int) (handled bool, code int) { return false, 0 }

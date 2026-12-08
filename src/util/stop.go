package util

import (
	"os"
	"os/signal"
	"sync"
	"syscall"
)

var (
	stopCh   = make(chan struct{})
	stopOnce sync.Once
	sigOnce  sync.Once
)

// StopChan закрывается, когда запрошена остановка (сигнал или команда остановки службы).
func StopChan() <-chan struct{} { return stopCh }

// Stopping сообщает, что запрошена остановка: длинные операции проверяют это между элементами.
func Stopping() bool {
	select {
	case <-stopCh:
		return true
	default:
		return false
	}
}

// RequestStop запрашивает остановку (повторные вызовы игнорируются).
func RequestStop(reason string) {
	stopOnce.Do(func() {
		Logf("%s: программа остановится после текущей операции (повторный сигнал - немедленный выход)", reason)
		close(stopCh)
	})
}

// InstallSignalHandler: первый Ctrl+C или SIGTERM запрашивает мягкую остановку, второй завершает
// программу немедленно (код 130).
func InstallSignalHandler() {
	sigOnce.Do(func() {
		sig := make(chan os.Signal, 2)
		signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
		go func() {
			<-sig
			RequestStop("Получен сигнал остановки")
			<-sig
			os.Exit(130)
		}()
	})
}

// ResetStop снимает запрос остановки; используется только в тестах.
func ResetStop() {
	stopCh = make(chan struct{})
	stopOnce = sync.Once{}
}

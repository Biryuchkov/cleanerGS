//go:build windows

package util

import (
	"time"

	"golang.org/x/sys/windows/svc"
)

// IsWindowsService сообщает, что процесс запущен диспетчером служб Windows.
func IsWindowsService() bool {
	ok, err := svc.IsWindowsService()
	return err == nil && ok
}

// RunAsService подключает программу к диспетчеру служб Windows: сообщает ему о запуске, выполняет
// body и по команде Stop/Shutdown запрашивает мягкую остановку (RequestStop), ожидая завершения
// текущей операции. Если процесс запущен не службой (например, из консоли), ничего не делает
// (handled=false), и программа работает в обычном режиме.
func RunAsService(name string, body func() int) (handled bool, code int) {
	if !IsWindowsService() {
		return false, 0
	}
	h := &winService{body: body}
	if err := svc.Run(name, h); err != nil {
		Logf("[ОШИБКА] не удалось запустить службу Windows: %v", err)
		return true, 1
	}
	return true, h.code
}

type winService struct {
	body func() int
	code int
}

// maxStopWait - сколько ждать завершения текущей операции после команды остановки.
const maxStopWait = 10 * time.Minute

func (h *winService) Execute(_ []string, requests <-chan svc.ChangeRequest, status chan<- svc.Status) (bool, uint32) {
	const accepted = svc.AcceptStop | svc.AcceptShutdown
	status <- svc.Status{State: svc.StartPending}

	done := make(chan int, 1)
	go func() { done <- RunProtected(h.body) }()
	status <- svc.Status{State: svc.Running, Accepts: accepted}

	for {
		select {
		case req := <-requests:
			switch req.Cmd {
			case svc.Interrogate:
				status <- req.CurrentStatus
			case svc.Stop, svc.Shutdown:
				RequestStop("Получена команда остановки службы")
				return h.waitStop(done, status)
			}
		case code := <-done:
			// программа завершилась сама (например, один проход без CYCLEDELAY)
			h.code = code
			status <- svc.Status{State: svc.StopPending}
			if code != 0 {
				return true, uint32(code)
			}
			return false, 0
		}
	}
}

// waitStop ждёт завершения body, регулярно сообщая диспетчеру, что служба останавливается.
func (h *winService) waitStop(done <-chan int, status chan<- svc.Status) (bool, uint32) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	deadline := time.After(maxStopWait)
	var checkpoint uint32
	for {
		checkpoint++
		status <- svc.Status{State: svc.StopPending, CheckPoint: checkpoint, WaitHint: 15000}
		select {
		case h.code = <-done:
			return false, 0
		case <-deadline:
			Logf("[ПРЕДУПРЕЖДЕНИЕ] текущая операция не завершилась за %s, служба остановлена принудительно", maxStopWait)
			return false, 0
		case <-ticker.C:
		}
	}
}

package util

import (
	"fmt"
	"os"
	"os/signal"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

var delayRe = regexp.MustCompile(`(?i)^(\d+(?:[.,]\d+)?)\s*(m|min|mins|minute|minutes|мин|минута|минуты|минут|h|hr|hrs|hour|hours|ч|час|часа|часов)$`)

// ParseDelay разбирает задержку между циклами: число и единица измерения, минуты или часы
// ("30m", "45 мин", "2h", "1.5 ч"). Пустое значение и нулевая задержка возвращают 0 (без повторов).
func ParseDelay(s string) (time.Duration, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, nil
	}
	m := delayRe.FindStringSubmatch(s)
	if m == nil {
		return 0, fmt.Errorf("неверное значение задержки %q: укажите число и единицу - минуты (30m, 45 мин) или часы (2h, 1.5 ч)", s)
	}
	n, err := strconv.ParseFloat(strings.Replace(m[1], ",", ".", 1), 64)
	if err != nil {
		return 0, fmt.Errorf("неверное значение задержки %q: %w", s, err)
	}
	unit := time.Minute
	switch []rune(strings.ToLower(m[2]))[0] {
	case 'h', 'ч':
		unit = time.Hour
	}
	return time.Duration(n * float64(unit)), nil
}

// RunCycles выполняет fn один раз (delay == 0) или повторяет её с паузой delay между
// циклами до получения сигнала остановки (Ctrl+C, SIGTERM). По сигналу текущий цикл
// завершается, повторный сигнал завершает программу немедленно. fn получает номер цикла и
// возвращает число ошибок; в режиме без повторов RunCycles возвращает это число.
func RunCycles(delay time.Duration, fn func(cycle int) int) int {
	if delay <= 0 {
		return fn(1)
	}
	stop := make(chan struct{})
	sig := make(chan os.Signal, 2)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-sig
		Logf("Получен сигнал остановки: программа завершится после текущего цикла (повторный сигнал - немедленный выход)")
		close(stop)
		<-sig
		os.Exit(130)
	}()
	runCycles(delay, fn, stop)
	return 0
}

func runCycles(delay time.Duration, fn func(cycle int) int, stop <-chan struct{}) {
	for cycle := 1; ; cycle++ {
		Logf("=== Цикл %d ===", cycle)
		errs := fn(cycle)
		select {
		case <-stop:
			Logf("Остановлено после цикла %d", cycle)
			return
		default:
		}
		next := time.Now().Add(delay)
		Logf("Цикл %d завершён (ошибок: %d). Следующий цикл через %s, в %s", cycle, errs, delay, next.Format("2006-01-02 15:04:05"))
		select {
		case <-stop:
			Logf("Остановлено")
			return
		case <-time.After(delay):
		}
	}
}

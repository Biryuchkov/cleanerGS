package util

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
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
// циклами, пока не запрошена остановка (Ctrl+C, SIGTERM, остановка службы; см. StopChan).
// fn получает номер цикла и возвращает число ошибок; в режиме без повторов RunCycles
// возвращает это число. Длинные операции внутри fn завершаются сами по Stopping().
func RunCycles(delay time.Duration, fn func(cycle int) int) int {
	if delay <= 0 {
		return fn(1)
	}
	runCycles(delay, fn, StopChan())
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

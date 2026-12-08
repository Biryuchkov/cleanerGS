package util

import (
	"testing"
	"time"
)

func TestParseDelay(t *testing.T) {
	ok := map[string]time.Duration{
		"":        0,
		"0m":      0,
		"30m":     30 * time.Minute,
		"45 мин":  45 * time.Minute,
		"2h":      2 * time.Hour,
		"1.5h":    90 * time.Minute,
		"1,5 ч":   90 * time.Minute,
		" 3 Часа": 3 * time.Hour,
		"15 MIN":  15 * time.Minute,
	}
	for in, want := range ok {
		got, err := ParseDelay(in)
		if err != nil || got != want {
			t.Errorf("%q: got %v, %v; want %v", in, got, err, want)
		}
	}
	for _, in := range []string{"30", "m", "2d", "abc", "-5m", "1h30m"} {
		if _, err := ParseDelay(in); err == nil {
			t.Errorf("%q: ожидалась ошибка (нужна единица минуты/часы)", in)
		}
	}
}

func TestRunCyclesRepeatsUntilStopped(t *testing.T) {
	stop := make(chan struct{})
	var cycles []int
	done := make(chan struct{})
	go func() {
		runCycles(5*time.Millisecond, func(c int) int {
			cycles = append(cycles, c)
			if c == 3 {
				close(stop)
			}
			return 0
		}, stop)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("цикл не остановился")
	}
	if len(cycles) != 3 || cycles[2] != 3 {
		t.Errorf("циклы: %v", cycles)
	}
}

func TestRunCyclesSingleRun(t *testing.T) {
	n := 0
	if got := RunCycles(0, func(c int) int { n++; return 7 }); got != 7 || n != 1 {
		t.Errorf("без задержки: цикл должен быть один, got=%d n=%d", got, n)
	}
}

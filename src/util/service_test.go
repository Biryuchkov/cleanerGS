package util

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestParseBool(t *testing.T) {
	for in, want := range map[string]bool{
		"true": true, "TRUE": true, " 1 ": true, "yes": true, "On": true, "да": true, "y": true,
		"": false, "false": false, "0": false, "no": false, "off": false, "service": false,
	} {
		if got := ParseBool(in); got != want {
			t.Errorf("%q: got %v, want %v", in, got, want)
		}
	}
}

func TestRotatingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "x.log")
	r, err := OpenLogFile(path, 1) // 1 МБ
	if err != nil {
		t.Fatal(err)
	}
	line := strings.Repeat("a", 1023) + "\n" // 1 КБ
	for i := 0; i < 1024*3+100; i++ {        // около 3 МБ: три ротации
		if _, err := r.Write([]byte(line)); err != nil {
			t.Fatal(err)
		}
	}
	r.Close()
	for _, name := range []string{"x.log", "x.log.1", "x.log.2", "x.log.3"} {
		if _, err := os.Stat(filepath.Join(filepath.Dir(path), name)); err != nil {
			t.Errorf("нет файла %s: %v", name, err)
		}
	}
	if _, err := os.Stat(path + ".4"); err == nil {
		t.Errorf("старых файлов должно быть не больше трёх")
	}
	if st, _ := os.Stat(path); st.Size() > 1024*1024 {
		t.Errorf("текущий файл больше лимита: %d", st.Size())
	}
}

func TestSetupServiceLogAndWorkDir(t *testing.T) {
	dir := t.TempDir()
	old, _ := os.Getwd()
	defer os.Chdir(old)
	cleanup, err := SetupService("prog", map[string]string{"WORKDIR": dir, "LOGFILE": "run.log", "LOGMAXMB": "5"}, true)
	if err != nil {
		t.Fatal(err)
	}
	Logf("проверка журнала")
	cleanup()
	data, err := os.ReadFile(filepath.Join(dir, "run.log"))
	if err != nil || !strings.Contains(string(data), "проверка журнала") {
		t.Fatalf("журнал: %q, %v", data, err)
	}
	if !strings.Contains(string(data), time.Now().Format("2006-01-02")) {
		t.Errorf("в файле журнала должна быть дата: %q", data)
	}
	if _, err := SetupService("prog", map[string]string{"LOGMAXMB": "abc", "LOGFILE": "x.log"}, false); err == nil {
		t.Errorf("неверный LOGMAXMB должен давать ошибку")
	}
	if _, err := SetupService("prog", map[string]string{"WORKDIR": filepath.Join(dir, "нет")}, false); err == nil {
		t.Errorf("несуществующий WORKDIR должен давать ошибку")
	}
}

func TestExecuteSinglePass(t *testing.T) {
	ResetStop()
	calls := 0
	p := Program{
		Name: "t", Run: true, EnvFile: "env.txt", Usage: func() {},
		LoadConfig: func(string) (map[string]string, error) { return map[string]string{}, nil },
		RunOnce:    func(string, bool) int { calls++; return 3 },
	}
	if code := p.Execute(); code != 1 || calls != 1 {
		t.Errorf("code=%d calls=%d: ожидалось 1 и один проход при ошибках", code, calls)
	}
	p.RunOnce = func(string, bool) int { return 0 }
	if code := p.Execute(); code != 0 {
		t.Errorf("code=%d, ожидался 0", code)
	}
}

func TestExecuteServiceLoopStopsOnRequest(t *testing.T) {
	ResetStop()
	defer ResetStop()
	dir := t.TempDir()
	logPath := filepath.Join(dir, "svc.log")
	calls := 0
	p := Program{
		Name: "t", Run: true, EnvFile: "env.txt", Usage: func() {},
		LoadConfig: func(string) (map[string]string, error) {
			return map[string]string{"RUNASSERVICE": "true", "CYCLEDELAY": "0.01m", "LOGFILE": logPath}, nil
		},
		RunOnce: func(string, bool) int {
			calls++
			if calls == 3 {
				RequestStop("тестовая остановка")
			}
			return 1
		},
	}
	done := make(chan int, 1)
	go func() { done <- p.Execute() }()
	select {
	case code := <-done:
		if code != 0 || calls != 3 {
			t.Errorf("code=%d calls=%d: ожидались 0 (остановка штатная) и 3 цикла", code, calls)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("служба не остановилась")
	}
	data, _ := os.ReadFile(logPath)
	if !strings.Contains(string(data), "режиме службы") || !strings.Contains(string(data), "Цикл 3") {
		t.Errorf("журнал службы: %s", data)
	}
}

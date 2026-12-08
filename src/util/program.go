package util

import (
	"fmt"
	"os"
	"path/filepath"
)

// Program описывает запуск утилиты: общая для cleanerGS и cleanerGWC логика режимов
// (--run/--dry-run), службы (RUNASSERVICE), журнала, цикла (CYCLEDELAY) и остановки.
type Program struct {
	Name      string // имя программы для сообщений и файла журнала
	EnvFile   string // значение --env-file
	Run, Dry  bool
	Once      bool
	HaveFlags bool   // были ли в командной строке какие-либо параметры
	Usage     func() // вывод справки
	// LoadConfig читает параметры (файл + переменные окружения).
	LoadConfig func(envPath string) (map[string]string, error)
	// RunOnce выполняет один цикл и возвращает число ошибок.
	RunOnce func(envPath string, dry bool) int
}

// Execute выполняет программу и возвращает код завершения.
func (p Program) Execute() int {
	// путь к env.txt фиксируем до возможной смены рабочего каталога
	envPath := ResolveEnvFile(p.EnvFile)
	if abs, err := filepath.Abs(envPath); err == nil {
		envPath = abs
	}
	cfg, cfgErr := p.LoadConfig(envPath)
	service := cfgErr == nil && ParseBool(cfg["RUNASSERVICE"])

	if !p.Run && !p.Dry {
		if service {
			Fatalf("Режим службы (RUNASSERVICE): укажите --run или --dry-run в параметрах запуска службы")
		}
		p.Usage()
		if p.HaveFlags {
			fmt.Fprintln(os.Stderr, "\nУкажите режим работы: --run или --dry-run.")
			return 2
		}
		return 0
	}
	if p.Run && p.Dry {
		Fatalf("Параметры --run и --dry-run взаимоисключающие")
	}
	if cfgErr != nil {
		Fatalf("Не удалось прочитать %s: %v", p.EnvFile, cfgErr)
	}

	InstallSignalHandler()
	if IsWindowsService() && !service {
		SetupService(p.Name, cfg, true) // журнал службы, чтобы причина отказа была видна
		Fatalf("Программа запущена как служба Windows, но режим службы не включён: задайте RUNASSERVICE='true' в env.txt или в окружении службы")
	}
	cleanup, err := SetupService(p.Name, cfg, service)
	if err != nil {
		Fatalf("%v", err)
	}
	defer cleanup()

	delay, err := ParseDelay(cfg["CYCLEDELAY"])
	if err != nil {
		Fatalf("CYCLEDELAY: %v", err)
	}
	if p.Once {
		delay = 0
	}
	body := func() int {
		return RunCycles(delay, func(int) int { return p.RunOnce(envPath, p.Dry) })
	}

	if service {
		Logf("%s %s: запуск в режиме службы (RUNASSERVICE), параметры: %s", p.Name, Version(), envPath)
		if delay == 0 {
			Logf("[ПРЕДУПРЕЖДЕНИЕ] CYCLEDELAY не задана (или указан --once): служба выполнит один проход и завершится")
		}
		if handled, code := RunAsService(p.Name, body); handled {
			return code
		}
		if runtimeIsWindows() {
			Logf("[ПРЕДУПРЕЖДЕНИЕ] RUNASSERVICE включена, но процесс запущен не диспетчером служб Windows: работа в консольном режиме")
		}
	}
	if code := RunProtected(body); code > 0 {
		return 1
	}
	return 0
}

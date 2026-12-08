package util

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"
)

var (
	logMu   sync.Mutex
	logOut  io.Writer = os.Stdout
	logDate bool      // писать дату в каждой строке (для файлов журнала)
)

// SetLogOutput направляет журнал в w. withDate добавляет дату к времени (нужно для файлов).
func SetLogOutput(w io.Writer, withDate bool) {
	logMu.Lock()
	defer logMu.Unlock()
	logOut, logDate = w, withDate
}

// Logf пишет строку журнала со временем (по умолчанию в стандартный вывод).
func Logf(format string, a ...any) {
	layout := "15:04:05"
	logMu.Lock()
	defer logMu.Unlock()
	if logDate {
		layout = "2006-01-02 15:04:05"
	}
	fmt.Fprintf(logOut, "%s %s\n", time.Now().Format(layout), fmt.Sprintf(format, a...))
}

// Fatalf выводит сообщение в stderr и в журнал (если он перенаправлен) и завершает программу с кодом 1.
func Fatalf(format string, a ...any) {
	msg := fmt.Sprintf(format, a...)
	fmt.Fprintln(os.Stderr, msg)
	logMu.Lock()
	if logOut != io.Writer(os.Stdout) {
		layout := "15:04:05"
		if logDate {
			layout = "2006-01-02 15:04:05"
		}
		fmt.Fprintf(logOut, "%s [ОШИБКА] %s\n", time.Now().Format(layout), msg)
	}
	logMu.Unlock()
	os.Exit(1)
}

// RotatingFile - файл журнала с ротацией по размеру: path -> path.1 -> path.2 -> path.3 (старые удаляются).
type RotatingFile struct {
	mu       sync.Mutex
	path     string
	maxBytes int64
	keep     int
	f        *os.File
	size     int64
}

// OpenLogFile открывает (или создаёт) файл журнала. maxMB <= 0 отключает ротацию.
func OpenLogFile(path string, maxMB int) (*RotatingFile, error) {
	r := &RotatingFile{path: path, maxBytes: int64(maxMB) * 1024 * 1024, keep: 3}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	if err := r.open(); err != nil {
		return nil, err
	}
	return r, nil
}

func (r *RotatingFile) open() error {
	f, err := os.OpenFile(r.path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644)
	if err != nil {
		return err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return err
	}
	r.f, r.size = f, st.Size()
	return nil
}

func (r *RotatingFile) rotate() error {
	r.f.Close()
	os.Remove(r.path + "." + strconv.Itoa(r.keep))
	for i := r.keep - 1; i >= 1; i-- {
		os.Rename(r.path+"."+strconv.Itoa(i), r.path+"."+strconv.Itoa(i+1))
	}
	os.Rename(r.path, r.path+".1")
	return r.open()
}

func (r *RotatingFile) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.maxBytes > 0 && r.size > 0 && r.size+int64(len(p)) > r.maxBytes {
		if err := r.rotate(); err != nil {
			return 0, err
		}
	}
	n, err := r.f.Write(p)
	r.size += int64(n)
	return n, err
}

func (r *RotatingFile) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.f.Close()
}

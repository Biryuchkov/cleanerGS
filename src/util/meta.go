package util

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/minio/minio-go/v7/pkg/encrypt"
)

// MetaKeys - переменные хранилища метаданных, которые могут быть заданы в окружении.
var MetaKeys = []string{
	"META_STORE", "META_S3_ENDPOINT", "META_S3_BUCKET", "META_S3_ACCESS_KEY", "META_S3_SECRET_KEY",
	"META_S3_REGION", "META_S3_PATH_STYLE", "META_S3_SSE",
}

// MetaStore - место, куда перед удалением сохраняются метаданные объектов.
//
// kind - «каталог» метаданных (./deleted-layers, ./deleted-data-sources и т. д.); scope - рабочая
// область (пусто, если не применимо). Методы возвращают описание места сохранения (путь или s3://...).
type MetaStore interface {
	// SaveJSON сохраняет документ doc под именем name.
	SaveJSON(kind, scope, name string, doc any, secret bool) (string, error)
	// SaveCSV сохраняет строки таблицы с заголовком header.
	SaveCSV(kind, scope string, header []string, recs [][]string) (string, error)
	// Check проверяет, что хранилище доступно для записи (до начала удалений).
	Check() error
	Describe() string
}

// NewLocalMeta - хранение в локальных каталогах (поведение по умолчанию).
func NewLocalMeta() MetaStore { return localMeta{} }

// NewMetaStore создаёт хранилище по META_STORE: local (по умолчанию) или s3.
// program (cleanerGS или cleanerGWC) задаёт префикс объектов в S3.
func NewMetaStore(program string, cfg map[string]string) (MetaStore, error) {
	switch strings.ToLower(strings.TrimSpace(cfg["META_STORE"])) {
	case "", "local":
		return localMeta{}, nil
	case "s3":
		return newS3Meta(program, cfg)
	}
	return nil, fmt.Errorf("META_STORE=%q: допустимо local или s3", cfg["META_STORE"])
}

// ---------------------------------------------------------------- локальные каталоги

type localMeta struct{}

func (localMeta) SaveJSON(kind, _, name string, doc any, secret bool) (string, error) {
	return SaveJSON(kind, name, doc, secret)
}

// SaveCSV дописывает строки в <kind>/deleted.csv; заголовок пишется в новый файл,
// а в существующем должен совпадать со столбцами.
func (localMeta) SaveCSV(kind, _ string, header []string, recs [][]string) (string, error) {
	path := filepath.Join(kind, "deleted.csv")
	return path, AppendCSV(path, header, recs)
}

func (localMeta) Check() error { return nil }

func (localMeta) Describe() string {
	return "локальные каталоги deleted-* в рабочем каталоге"
}

// AppendCSV дописывает строки в CSV-файл; заголовок пишется в новый файл, а в существующем
// должен совпадать с header.
func AppendCSV(path string, header []string, recs [][]string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if st, err := os.Stat(path); err == nil && st.Size() > 0 {
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		first, err := csv.NewReader(f).Read()
		f.Close()
		if err != nil {
			return fmt.Errorf("не удалось прочитать заголовок %s: %w", path, err)
		}
		if strings.Join(first, "\x00") != strings.Join(header, "\x00") {
			return fmt.Errorf("заголовок %s (%s) не совпадает со столбцами таблицы (%s)",
				path, strings.Join(first, ","), strings.Join(header, ","))
		}
		header = nil
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644)
	if err != nil {
		return err
	}
	w := csv.NewWriter(f)
	if header != nil {
		w.Write(header)
	}
	for _, rec := range recs {
		w.Write(rec)
	}
	w.Flush()
	if err := w.Error(); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// ---------------------------------------------------------------- S3 / MinIO

var bucketRe = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)

type s3Meta struct {
	client   *minio.Client
	bucket   string
	prefix   string // cleanerGS или cleanerGWC
	endpoint string
	sse      bool
}

func newS3Meta(program string, cfg map[string]string) (MetaStore, error) {
	endpoint := FirstNonEmpty(cfg["META_S3_ENDPOINT"], cfg["S3_ENDPOINT"])
	if endpoint == "" {
		return nil, fmt.Errorf("META_STORE=s3: не задан META_S3_ENDPOINT (или S3_ENDPOINT)")
	}
	// ключи доступа только отдельные: ключи чтения растров (S3_ACCESS_KEY) для записи копий не используются
	access, secret := cfg["META_S3_ACCESS_KEY"], cfg["META_S3_SECRET_KEY"]
	if access == "" || secret == "" {
		return nil, fmt.Errorf("META_STORE=s3: задайте отдельную пару ключей META_S3_ACCESS_KEY и META_S3_SECRET_KEY")
	}
	bucket := FirstNonEmpty(cfg["META_S3_BUCKET"], "gs-gwc")
	if !bucketRe.MatchString(bucket) {
		return nil, fmt.Errorf("META_S3_BUCKET=%q: имя бакета должно состоять из строчных латинских букв, цифр, точек и дефисов (3-63 символа)", bucket)
	}

	secure := !strings.EqualFold(cfg["S3_USE_SSL"], "false")
	host := endpoint
	if strings.Contains(endpoint, "://") {
		u, err := url.Parse(endpoint)
		if err != nil || u.Host == "" {
			return nil, fmt.Errorf("META_S3_ENDPOINT=%q: некорректный адрес", endpoint)
		}
		host, secure = u.Host, u.Scheme == "https"
	}
	opts := &minio.Options{
		Creds:  credentials.NewStaticV4(access, secret, ""),
		Secure: secure,
		Region: FirstNonEmpty(cfg["META_S3_REGION"], cfg["S3_REGION"], "us-east-1"),
	}
	if !strings.EqualFold(FirstNonEmpty(cfg["META_S3_PATH_STYLE"], cfg["S3_PATH_STYLE"]), "false") {
		opts.BucketLookup = minio.BucketLookupPath
	}
	client, err := minio.New(host, opts)
	if err != nil {
		return nil, fmt.Errorf("META_STORE=s3: %w", err)
	}
	return &s3Meta{client: client, bucket: bucket, prefix: program, endpoint: host, sse: ParseBool(cfg["META_S3_SSE"])}, nil
}

func (s *s3Meta) Describe() string {
	return fmt.Sprintf("S3/MinIO s3://%s/%s/ (%s)", s.bucket, s.prefix, s.endpoint)
}

// s3RetryDelay - пауза между попытками загрузки (в тестах уменьшается).
var s3RetryDelay = 2 * time.Second

// s3PutTimeout - предельное время одной попытки загрузки (клиент minio сам повторяет запросы при сбоях сети).
var s3PutTimeout = 60 * time.Second

// put загружает объект; временные ошибки повторяются.
func (s *s3Meta) put(key string, data []byte, contentType string) error {
	opts := minio.PutObjectOptions{ContentType: contentType}
	if s.sse {
		opts.ServerSideEncryption = encrypt.NewSSE()
	}
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			time.Sleep(s3RetryDelay)
		}
		ctx, cancel := context.WithTimeout(context.Background(), s3PutTimeout)
		_, err = s.client.PutObject(ctx, s.bucket, key, bytes.NewReader(data), int64(len(data)), opts)
		cancel()
		if err == nil {
			return nil
		}
		// ошибки доступа и отсутствие бакета не лечатся повтором
		switch minio.ToErrorResponse(err).Code {
		case "AccessDenied", "NoSuchBucket", "InvalidAccessKeyId", "SignatureDoesNotMatch", "InvalidBucketName":
			return s.explain(err)
		}
	}
	return s.explain(err)
}

func (s *s3Meta) explain(err error) error {
	switch minio.ToErrorResponse(err).Code {
	case "NoSuchBucket":
		return fmt.Errorf("бакет %s не найден (его нужно создать заранее): %w", s.bucket, err)
	case "AccessDenied":
		return fmt.Errorf("нет права записи в s3://%s/%s/ (нужно s3:PutObject): %w", s.bucket, s.prefix, err)
	case "InvalidAccessKeyId", "SignatureDoesNotMatch":
		return fmt.Errorf("неверные META_S3_ACCESS_KEY/META_S3_SECRET_KEY: %w", err)
	}
	return err
}

// Check записывает служебный объект <prefix>/.write-check (перезаписывается каждый цикл).
func (s *s3Meta) Check() error {
	key := s.prefix + "/.write-check"
	if err := s.put(key, []byte(time.Now().UTC().Format(time.RFC3339)+"\n"), "text/plain"); err != nil {
		return fmt.Errorf("хранилище метаданных %s недоступно для записи: %w", s.Describe(), err)
	}
	return nil
}

// key строит ключ <prefix>/<kind>/[<scope>/]<file>; kind без "./".
func (s *s3Meta) key(kind, scope, file string) string {
	parts := []string{s.prefix, strings.TrimPrefix(strings.TrimPrefix(kind, "./"), ".\\")}
	if scope != "" {
		parts = append(parts, SafeFilename(scope))
	}
	return strings.Join(append(parts, file), "/")
}

// stamp - метка времени UTC с миллисекундами и номером в процессе: ключ не повторяется, поэтому объекты не перезаписываются
// и чтение (HEAD) для проверки существования не нужно (достаточно права s3:PutObject).
func stamp() string {
	return fmt.Sprintf("%s-%d", time.Now().UTC().Format("20060102T150405.000Z"), stampSeq.Add(1))
}

var stampSeq atomic.Uint64

func (s *s3Meta) SaveJSON(kind, scope, name string, doc any, _ bool) (string, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(doc); err != nil {
		return "", err
	}
	key := s.key(kind, scope, SafeFilename(name)+"."+stamp()+".json")
	if err := s.put(key, buf.Bytes(), "application/json"); err != nil {
		return "", err
	}
	return "s3://" + s.bucket + "/" + key, nil
}

func (s *s3Meta) SaveCSV(kind, scope string, header []string, recs [][]string) (string, error) {
	var buf bytes.Buffer
	w := csv.NewWriter(&buf)
	w.Write(header)
	for _, rec := range recs {
		w.Write(rec)
	}
	w.Flush()
	if err := w.Error(); err != nil {
		return "", err
	}
	key := s.key(kind, scope, "deleted-"+stamp()+".csv")
	if err := s.put(key, buf.Bytes(), "text/csv; charset=utf-8"); err != nil {
		return "", err
	}
	return "s3://" + s.bucket + "/" + key, nil
}

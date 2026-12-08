package util

import (
	"context"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rclone/gofakes3"
	"github.com/rclone/gofakes3/s3mem"
)

func fakeS3(t *testing.T) (endpoint string, read func(key string) string, keys func(prefix string) []string) {
	t.Helper()
	backend := s3mem.New()
	backend.CreateBucket(context.Background(), "gs-gwc")
	srv := httptest.NewServer(gofakes3.New(backend).Server())
	t.Cleanup(srv.Close)
	read = func(key string) string {
		obj, err := backend.GetObject(context.Background(), "gs-gwc", key, nil)
		if err != nil {
			t.Fatalf("объект %s: %v", key, err)
		}
		defer obj.Contents.Close()
		b, _ := io.ReadAll(obj.Contents)
		return string(b)
	}
	keys = func(prefix string) []string {
		list, err := backend.ListBucket(context.Background(), "gs-gwc", &gofakes3.Prefix{HasPrefix: true, Prefix: prefix}, gofakes3.ListBucketPage{})
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, o := range list.Contents {
			out = append(out, o.Key)
		}
		return out
	}
	return srv.URL, read, keys
}

func s3cfg(endpoint string) map[string]string {
	return map[string]string{
		"META_STORE": "s3", "META_S3_ENDPOINT": endpoint,
		"META_S3_ACCESS_KEY": "writer", "META_S3_SECRET_KEY": "writer-secret",
	}
}

func TestMetaStoreConfig(t *testing.T) {
	if m, err := NewMetaStore("cleanerGS", map[string]string{}); err != nil || m.Describe() == "" {
		t.Errorf("по умолчанию - локальное хранилище: %v", err)
	}
	if _, err := NewMetaStore("cleanerGS", map[string]string{"META_STORE": "ftp"}); err == nil {
		t.Errorf("неизвестный META_STORE должен давать ошибку")
	}
	cases := map[string]map[string]string{
		"нет адреса":               {"META_STORE": "s3", "META_S3_ACCESS_KEY": "a", "META_S3_SECRET_KEY": "b"},
		"нет отдельных ключей":     {"META_STORE": "s3", "META_S3_ENDPOINT": "http://x:9000"},
		"только ключи для чтения":  {"META_STORE": "s3", "META_S3_ENDPOINT": "http://x:9000", "S3_ACCESS_KEY": "a", "S3_SECRET_KEY": "b"},
		"бакет в верхнем регистре": {"META_STORE": "s3", "META_S3_ENDPOINT": "http://x:9000", "META_S3_ACCESS_KEY": "a", "META_S3_SECRET_KEY": "b", "META_S3_BUCKET": "GS-GWC"},
	}
	for name, cfg := range cases {
		if _, err := NewMetaStore("cleanerGS", cfg); err == nil {
			t.Errorf("%s: ожидалась ошибка", name)
		}
	}
	// адрес можно взять из S3_ENDPOINT, ключи - только META_S3_*
	cfg := map[string]string{"META_STORE": "s3", "S3_ENDPOINT": "http://x:9000", "META_S3_ACCESS_KEY": "a", "META_S3_SECRET_KEY": "b"}
	m, err := NewMetaStore("cleanerGS", cfg)
	if err != nil || !strings.Contains(m.Describe(), "s3://gs-gwc/cleanerGS/") {
		t.Errorf("describe=%v err=%v", m, err)
	}
}

func TestS3MetaSaveJSONAndCSV(t *testing.T) {
	endpoint, read, keys := fakeS3(t)
	m, err := NewMetaStore("cleanerGS", s3cfg(endpoint))
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Check(); err != nil {
		t.Fatalf("Check: %v", err)
	}
	if len(keys("cleanerGS/.write-check")) != 1 {
		t.Errorf("служебный объект проверки не создан: %v", keys("cleanerGS/"))
	}

	where, err := m.SaveJSON("./deleted-layers", "my ws", "layer:1", map[string]string{"a": "б"}, false)
	if err != nil || !strings.HasPrefix(where, "s3://gs-gwc/cleanerGS/deleted-layers/my ws/layer_1.") || !strings.HasSuffix(where, ".json") {
		t.Fatalf("SaveJSON: %q, %v", where, err)
	}
	key := strings.TrimPrefix(where, "s3://gs-gwc/")
	if body := read(key); !strings.Contains(body, `"a": "б"`) {
		t.Errorf("содержимое: %q", body)
	}
	// одноимённый объект не перезаписывается: ключ содержит метку времени
	w2, err := m.SaveJSON("./deleted-layers", "my ws", "layer:1", map[string]string{"a": "2"}, false)
	if err != nil || w2 == where {
		t.Errorf("повторное сохранение: %q (первое %q), %v", w2, where, err)
	}

	csvWhere, err := m.SaveCSV("./deleted-map-layer", "ws1", []string{"id", "name"}, [][]string{{"1", "a,b"}, {"2", "c"}})
	if err != nil || !strings.Contains(csvWhere, "/deleted-map-layer/ws1/deleted-") || !strings.HasSuffix(csvWhere, ".csv") {
		t.Fatalf("SaveCSV: %q, %v", csvWhere, err)
	}
	if body := read(strings.TrimPrefix(csvWhere, "s3://gs-gwc/")); body != "id,name\n1,\"a,b\"\n2,c\n" {
		t.Errorf("CSV: %q", body)
	}

	// у cleanerGWC свой префикс, области нет
	g, _ := NewMetaStore("cleanerGWC", s3cfg(endpoint))
	gw, err := g.SaveJSON("./deleted-layers-gwc", "", "tile_layer", map[string]int{"x": 1}, false)
	if err != nil || !strings.HasPrefix(gw, "s3://gs-gwc/cleanerGWC/deleted-layers-gwc/tile_layer.") {
		t.Errorf("GWC: %q, %v", gw, err)
	}
}

func TestS3MetaUnavailable(t *testing.T) {
	defer func(d, p time.Duration) { s3RetryDelay, s3PutTimeout = d, p }(s3RetryDelay, s3PutTimeout)
	s3RetryDelay, s3PutTimeout = 10*time.Millisecond, 300*time.Millisecond
	m, err := NewMetaStore("cleanerGS", s3cfg("http://127.0.0.1:1"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.SaveJSON("./deleted-layers", "ws", "x", 1, false); err == nil {
		t.Errorf("недоступный S3 должен давать ошибку (слой в этом случае удалять нельзя)")
	}
}

func TestLocalMeta(t *testing.T) {
	dir := t.TempDir()
	old, _ := os.Getwd()
	os.Chdir(dir)
	defer os.Chdir(old)
	m := NewLocalMeta()
	if err := m.Check(); err != nil {
		t.Fatal(err)
	}
	p, err := m.SaveJSON("./deleted-layers", "ws", "a", map[string]int{"x": 1}, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(p); err != nil || filepath.Base(p) != "a.json" {
		t.Errorf("локальный файл: %q, %v", p, err)
	}
	h := []string{"id", "name"}
	m.SaveCSV("./deleted-map-layer", "ws", h, [][]string{{"1", "a"}})
	if _, err := m.SaveCSV("./deleted-map-layer", "ws", h, [][]string{{"2", "b"}}); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join("deleted-map-layer", "deleted.csv"))
	if string(b) != "id,name\n1,a\n2,b\n" {
		t.Errorf("локальный CSV (в прежнем формате, один файл): %q", b)
	}
}

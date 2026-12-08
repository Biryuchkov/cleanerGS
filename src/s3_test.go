package main

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/rclone/gofakes3"
	"github.com/rclone/gofakes3/s3mem"
)

func TestLocate(t *testing.T) {
	c := NewS3Checker(map[string]string{"S3_ENDPOINT": "http://minio.local:9000", "S3_ALIAS": "myminio"})
	cases := []struct {
		url    string
		bucket string
		key    string
		ok     bool
	}{
		{"s3://rasters/a/b%20c.tif?awsRegion=US_WEST_2&useAnon=true", "rasters", "a/b c.tif", true},
		{"myminio://rasters/x.tiff", "rasters", "x.tiff", true},
		{"cog://s3://rasters/x.tif", "rasters", "x.tif", true},
		{"cog://http://minio.local:9000/rasters/dir/x.tif", "rasters", "dir/x.tif", true},
		{"http://rasters.minio.local:9000/dir/x.tif", "rasters", "dir/x.tif", true},
		{"https://example.com/rasters/x.tif", "", "", false},
		{"file:data/geotif/x.tif", "", "", false},
		{"s3://rasters", "", "", false},
		{"other://rasters/x.tif", "", "", false},
	}
	for _, tc := range cases {
		loc, ok := c.Locate(tc.url)
		if ok != tc.ok || loc.bucket != tc.bucket || loc.key != tc.key {
			t.Errorf("%s: got (%q,%q,%v), want (%q,%q,%v)", tc.url, loc.bucket, loc.key, ok, tc.bucket, tc.key, tc.ok)
		}
	}
}

// Проверка против встроенного S3-совместимого сервера (gofakes3).
func TestCheckS3(t *testing.T) {
	backend := s3mem.New()
	backend.CreateBucket(context.Background(), "rasters")
	srv := httptest.NewServer(gofakes3.New(backend).Server())
	defer srv.Close()
	const key = "dir/x.tif"
	if _, err := backend.PutObject(context.Background(), "rasters", key, map[string]string{"Last-Modified": time.Now().UTC().Format(http.TimeFormat)}, bytes.NewReader([]byte("data")), 4); err != nil {
		t.Fatal(err)
	}

	ep := strings.TrimPrefix(srv.URL, "http://")
	cfg := map[string]string{"S3_ENDPOINT": srv.URL, "S3_ACCESS_KEY": "k", "S3_SECRET_KEY": "s", "S3_ALIAS": "myminio"}
	chk := NewSourceChecker(cfg, NewPG(cfg, nil), "")
	doc := func(typ, url string) *SourceInfo { return &SourceInfo{StoreType: typ, URL: url} }
	for _, tc := range []struct{ url, want string }{
		{"s3://rasters/" + key, statusOK},
		{"s3://rasters/" + key + "?awsRegion=US_WEST_2", statusOK},
		{"myminio://rasters/" + key, statusOK},
		{"cog://http://" + ep + "/rasters/" + key, statusOK},
		{"s3://rasters/no/such/object.tif", statusMissing},
		{"s3://no-such-bucket/" + key, statusMissing},
		{"https://example.com/a/b.tif", statusUnknown},
	} {
		got, detail, err := chk.Check(doc("S3GeoTiff", tc.url))
		if err != nil || got != tc.want {
			t.Errorf("%s: got %q (%s) err=%v, want %q", tc.url, got, detail, err, tc.want)
		} else {
			t.Logf("%s -> %s: %s", tc.url, got, detail)
		}
	}

	// S3 не настроен: источник не проверяется
	got, _, _ := NewSourceChecker(map[string]string{"S3_ALIAS": "myminio"}, nil, "").Check(doc("S3GeoTiff", "s3://rasters/"+key))
	if got != statusUnknown {
		t.Errorf("без настроек S3: got %q, want unknown", got)
	}

	// сервер недоступен: ошибка проверки, а не статус «missing»
	srv.Close()
	bad := NewSourceChecker(cfg, NewPG(cfg, nil), "")
	if got, _, err := bad.Check(doc("S3GeoTiff", "s3://rasters/"+key)); err == nil {
		t.Errorf("недоступный S3 должен давать ошибку, получен статус %q", got)
	}
}

func TestStripDriveSlash(t *testing.T) {
	for in, want := range map[string]string{
		"/C:/data/x.tif": "C:/data/x.tif",
		"C:/data/x.tif":  "C:/data/x.tif",
		"/opt/data/x":    "/opt/data/x",
		"data/x.tif":     "data/x.tif",
	} {
		if got := stripDriveSlash(in); got != want {
			t.Errorf("%q: got %q, want %q", in, got, want)
		}
	}
}

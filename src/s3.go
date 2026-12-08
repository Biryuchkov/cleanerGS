package main

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

// s3Location - объект в S3/MinIO, на который ссылается хранилище GeoServer.
type s3Location struct{ bucket, key string }

// S3Checker проверяет существование объектов в S3/MinIO.
type S3Checker struct {
	endpoint string // host[:port]
	secure   bool
	alias    string
	cfg      map[string]string
	client   *minio.Client
	cache    map[s3Location]bool
}

func NewS3Checker(cfg map[string]string) *S3Checker {
	c := &S3Checker{cfg: cfg, alias: strings.ToLower(cfg["S3_ALIAS"]), cache: map[s3Location]bool{}}
	ep := cfg["S3_ENDPOINT"]
	if ep == "" {
		return c
	}
	c.secure = !strings.EqualFold(cfg["S3_USE_SSL"], "false")
	if !strings.Contains(ep, "://") {
		ep = map[bool]string{true: "https", false: "http"}[c.secure] + "://" + ep
	}
	if u, err := url.Parse(ep); err == nil {
		c.endpoint = u.Host
		c.secure = u.Scheme == "https"
	}
	return c
}

// Configured сообщает, заданы ли параметры подключения к S3/MinIO.
func (c *S3Checker) Configured() bool {
	return c.endpoint != "" && c.cfg["S3_ACCESS_KEY"] != "" && c.cfg["S3_SECRET_KEY"] != ""
}

func sameHost(a, b string) bool {
	norm := func(h string) string {
		h = strings.ToLower(h)
		h = strings.TrimSuffix(h, ":80")
		return strings.TrimSuffix(h, ":443")
	}
	return norm(a) == norm(b)
}

// Locate разбирает URL источника растра и возвращает объект S3.
// ok=false - URL не относится к настроенному S3/MinIO.
func (c *S3Checker) Locate(raw string) (loc s3Location, ok bool) {
	raw = strings.TrimPrefix(raw, "cog://")
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" {
		return loc, false
	}
	scheme := strings.ToLower(u.Scheme)
	switch {
	case scheme == "s3" || (c.alias != "" && scheme == c.alias):
		loc = s3Location{u.Host, strings.TrimPrefix(u.Path, "/")}
	case (scheme == "http" || scheme == "https") && c.endpoint != "":
		switch {
		case sameHost(u.Host, c.endpoint): // path-style: http://host/bucket/key
			bucket, key, _ := strings.Cut(strings.TrimPrefix(u.Path, "/"), "/")
			loc = s3Location{bucket, key}
		case strings.HasSuffix(strings.ToLower(u.Host), "."+strings.ToLower(c.endpoint)): // virtual-host
			loc = s3Location{u.Host[:len(u.Host)-len(c.endpoint)-1], strings.TrimPrefix(u.Path, "/")}
		default:
			return loc, false
		}
	default:
		return loc, false
	}
	if loc.bucket == "" || loc.key == "" {
		return s3Location{}, false
	}
	return loc, true
}

func (c *S3Checker) connect() (*minio.Client, error) {
	if c.client != nil {
		return c.client, nil
	}
	opts := &minio.Options{
		Creds:  credentials.NewStaticV4(c.cfg["S3_ACCESS_KEY"], c.cfg["S3_SECRET_KEY"], ""),
		Secure: c.secure,
		Region: c.cfg["S3_REGION"],
	}
	if !strings.EqualFold(c.cfg["S3_PATH_STYLE"], "false") {
		opts.BucketLookup = minio.BucketLookupPath
	}
	cl, err := minio.New(c.endpoint, opts)
	if err != nil {
		return nil, &SourceCheckError{"не удалось создать клиент S3: " + err.Error()}
	}
	c.client = cl
	return cl, nil
}

// Exists проверяет существование объекта (HEAD).
func (c *S3Checker) Exists(loc s3Location) (bool, error) {
	if v, ok := c.cache[loc]; ok {
		return v, nil
	}
	cl, err := c.connect()
	if err != nil {
		return false, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, err = cl.StatObject(ctx, loc.bucket, loc.key, minio.StatObjectOptions{})
	if err == nil {
		c.cache[loc] = true
		return true, nil
	}
	resp := minio.ToErrorResponse(err)
	switch resp.Code {
	case "NoSuchKey", "NoSuchBucket", "NotFound":
		c.cache[loc] = false
		return false, nil
	}
	return false, &SourceCheckError{fmt.Sprintf("не удалось проверить s3://%s/%s: %v", loc.bucket, loc.key, err)}
}

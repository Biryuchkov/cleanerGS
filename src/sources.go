package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

const (
	statusOK      = "ok"
	statusMissing = "missing"
	statusUnknown = "unknown"
)

// SourceCheckError - не удалось определить состояние источника (БД недоступна и т.п.).
type SourceCheckError struct{ msg string }

func (e *SourceCheckError) Error() string { return e.msg }

type SourceChecker struct {
	cfg     map[string]string
	dataDir string
	pg      *PG
	cache   map[[2]string]bool
	s3      *S3Checker
}

func NewSourceChecker(cfg map[string]string, pg *PG, dataDir string) *SourceChecker {
	return &SourceChecker{cfg: cfg, dataDir: dataDir, pg: pg, cache: map[[2]string]bool{}, s3: NewS3Checker(cfg)}
}

func (c *SourceChecker) relationExists(schema, table string) (bool, error) {
	key := [2]string{schema, table}
	if v, ok := c.cache[key]; ok {
		return v, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	conn, err := c.pg.Conn(ctx)
	if err != nil {
		return false, err
	}
	var ok bool
	err = conn.QueryRow(ctx,
		"SELECT to_regclass(format('%I.%I', $1::text, $2::text)) IS NOT NULL", schema, table).Scan(&ok)
	if err != nil {
		return false, &SourceCheckError{"ошибка запроса к PostgreSQL: " + err.Error()}
	}
	c.cache[key] = ok
	return ok, nil
}

// sqlTablesExist планирует SQL (EXPLAIN, без выполнения) в read-only транзакции.
// nil - иная ошибка, вывод сделать нельзя.
func (c *SourceChecker) sqlTablesExist(sql string) (*bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	conn, err := c.pg.Conn(ctx)
	if err != nil {
		return nil, err
	}
	tx, err := conn.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, &SourceCheckError{"ошибка PostgreSQL: " + err.Error()}
	}
	defer tx.Rollback(context.Background())
	_, err = tx.Exec(ctx, "EXPLAIN "+sql)
	t, f := true, false
	if err == nil {
		return &t, nil
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return nil, &SourceCheckError{"ошибка PostgreSQL: " + err.Error()}
	}
	if pgErr.Code == "42P01" || pgErr.Code == "3F000" {
		return &f, nil
	}
	return nil, nil
}

// SourceInfo - сведения об источнике данных слоя, не зависящие от способа чтения каталога.
type SourceInfo struct {
	StoreType  string
	URL        string
	Params     map[string]string // connectionParameters хранилища
	ResName    string
	NativeName string
	VirtualSQL string // SQL представления (virtual table) с подставленными значениями по умолчанию
	HasVirtual bool
	StoreOnly  bool // хранилище без ресурсов: проверяется только его собственный источник (файл, S3)
}

// Check возвращает статус источника и описание.
func (c *SourceChecker) Check(si *SourceInfo) (string, string, error) {
	params := si.Params

	if strings.EqualFold(params["dbtype"], "postgis") {
		if si.StoreOnly {
			return statusUnknown, "хранилище PostGIS без слоёв: наличие источника не определяется", nil
		}
		if params["database"] != c.cfg["PGDATABASE"] {
			return statusUnknown, fmt.Sprintf("БД '%s' не совпадает с PGDATABASE", params["database"]), nil
		}
		if si.HasVirtual {
			found, err := c.sqlTablesExist(si.VirtualSQL)
			switch {
			case err != nil:
				return "", "", err
			case found == nil:
				return statusUnknown, "SQL-представление (virtual table) не удалось проверить", nil
			case *found:
				return statusOK, "таблицы SQL-представления существуют", nil
			}
			return statusMissing, "в БД нет таблицы или схемы из SQL-представления (virtual table)", nil
		}
		schema := firstNonEmpty(params["schema"], "public")
		table := firstNonEmpty(si.NativeName, si.ResName)
		ok, err := c.relationExists(schema, table)
		if err != nil {
			return "", "", err
		}
		if ok {
			return statusOK, fmt.Sprintf("таблица %s.%s существует", schema, table), nil
		}
		return statusMissing, fmt.Sprintf("таблица %s.%s не найдена в БД", schema, table), nil
	}

	u := si.URL
	if u == "" {
		u = params["url"]
	}
	if loc, ok := c.s3.Locate(u); ok {
		if !c.s3.Configured() {
			return statusUnknown, "источник в S3/MinIO, но S3_ENDPOINT/S3_ACCESS_KEY/S3_SECRET_KEY не заданы", nil
		}
		exists, err := c.s3.Exists(loc)
		if err != nil {
			return "", "", err
		}
		if exists {
			return statusOK, fmt.Sprintf("объект s3://%s/%s существует", loc.bucket, loc.key), nil
		}
		return statusMissing, fmt.Sprintf("объект s3://%s/%s не найден", loc.bucket, loc.key), nil
	}
	u = strings.TrimPrefix(u, "cog://")
	if strings.HasPrefix(u, "file:") {
		p := u[5:]
		if strings.HasPrefix(p, "//") {
			if pu, err := url.Parse(u); err == nil {
				p = pu.Path
			}
		}
		if un, err := url.PathUnescape(p); err == nil {
			p = un
		}
		if runtime.GOOS == "windows" {
			p = stripDriveSlash(p)
		}
		if !filepath.IsAbs(p) {
			if c.dataDir == "" {
				return statusUnknown, fmt.Sprintf("относительный путь %s, каталог данных GeoServer неизвестен (GSDATADIR)", p), nil
			}
			p = filepath.Join(c.dataDir, p)
		}
		if _, err := os.Stat(p); err == nil {
			return statusOK, fmt.Sprintf("файл %s существует", p), nil
		}
		return statusMissing, fmt.Sprintf("файл %s не найден", p), nil
	}
	return statusUnknown, fmt.Sprintf("тип источника не поддерживается (%s)", si.StoreType), nil
}

var driveSlashRe = regexp.MustCompile(`^/[A-Za-z]:`)

// stripDriveSlash превращает «/C:/data/x.tif» (из file:/C:/data/x.tif) в «C:/data/x.tif».
func stripDriveSlash(p string) string {
	if driveSlashRe.MatchString(p) {
		return p[1:]
	}
	return p
}

func isLocalAddress(host string) bool {
	ips, err := net.LookupIP(host)
	if err != nil {
		return false
	}
	local, _ := net.InterfaceAddrs()
	for _, ip := range ips {
		if ip.IsLoopback() {
			return true
		}
		for _, a := range local {
			if n, ok := a.(*net.IPNet); ok && n.IP.Equal(ip) {
				return true
			}
		}
	}
	return false
}

// detectDataDir ищет каталог данных локального GeoServer в аргументах/окружении процессов.
func detectDataDir() string {
	entries, _ := os.ReadDir("/proc")
	for _, e := range entries {
		pid := e.Name()
		if pid == "" || pid[0] < '0' || pid[0] > '9' {
			continue
		}
		for _, f := range []struct{ file, prefix string }{
			{"cmdline", "-DGEOSERVER_DATA_DIR="}, {"environ", "GEOSERVER_DATA_DIR="},
		} {
			data, err := os.ReadFile("/proc/" + pid + "/" + f.file)
			if err != nil {
				continue
			}
			for _, item := range strings.Split(string(data), "\x00") {
				if strings.HasPrefix(item, f.prefix) {
					return strings.TrimPrefix(item, f.prefix)
				}
			}
		}
	}
	return ""
}

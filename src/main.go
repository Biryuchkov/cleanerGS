// cleanerGS - удаляет из GeoServer слои с утраченными источниками данных.
//
// Для каждого слоя рабочей области GSWORKSPACE проверяется существование
// источника данных. Если источника нет И слой не работает (WMS GetMap
// возвращает ошибку), то:
//   - метаданные слоя -> ./deleted-layers/<слой>.json, слой удаляется;
//   - если в хранилище не осталось других слоёв, метаданные хранилища ->
//     ./deleted-data-sources/<хранилище>.json, хранилище удаляется.
//
// Каталог читается через REST API GeoServer; если задана GSSCHEMA (GeoServer с
// модулем JDBCConfig), - из таблиц JDBCConfig в этой схеме БД GSDATABASE (если
// не задана - PGDATABASE) на сервере PGHOST/PGPORT с учётными данными
// PGUSER/PGPASSWORD. Удаление всегда выполняется через REST API.
//
// Параметры берутся из env.txt в текущем каталоге (переменные реального
// окружения имеют приоритет). Необязательные: GSPORT (8080), GSPATH (/geoserver),
// GSSCHEME (http), GSDATADIR (каталог данных GeoServer; для локального
// GeoServer определяется автоматически).
//
// Проверка источника: PostGIS - наличие таблицы (или таблиц SQL-представления)
// в БД; хранилища с file:-URL - наличие файла; растры в S3/MinIO (URL s3://,
// alias://, cog://s3://..., cog://http(s)://<S3_ENDPOINT>/...) - наличие
// объекта в бакете (параметры S3_ENDPOINT, S3_ACCESS_KEY, S3_SECRET_KEY,
// S3_REGION, S3_PATH_STYLE, S3_USE_SSL, S3_ALIAS); прочее - «неизвестно», такой
// слой не удаляется.
package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"cleanergs/util"
)

var (
	logf   = util.Logf
	fatalf = util.Fatalf
)

func main() {
	run := flag.Bool("run", false, "выполнить очистку (удаление слоёв и хранилищ)")
	dryRun := flag.Bool("dry-run", false, "только показать, что было бы удалено; ничего не меняет")
	envFile := flag.String("env-file", "env.txt", "файл с параметрами подключения")
	once := flag.Bool("once", false, "выполнить один цикл, даже если задана CYCLEDELAY")
	showVersion := flag.Bool("version", false, "показать версию и выйти")
	flag.Usage = usage
	flag.Parse()

	if *showVersion {
		fmt.Println(util.VersionString("cleanerGS"))
		return
	}
	if flag.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "Неизвестный аргумент: %s\n\n", flag.Arg(0))
		usage()
		os.Exit(2)
	}
	os.Exit(util.Program{
		Name: "cleanerGS", EnvFile: *envFile, Run: *run, Dry: *dryRun, Once: *once,
		HaveFlags: flag.NFlag() > 0, Usage: usage, LoadConfig: loadConfig, RunOnce: runOnce,
	}.Execute())
}

func loadConfig(envFile string) (map[string]string, error) {
	cfg, err := util.LoadEnv(util.ResolveEnvFile(envFile))
	if err != nil {
		return nil, err
	}
	util.OverrideFromOS(cfg, append(append([]string{"GSPATH", "GSSCHEME", "TUNHOSTKEY", "CYCLEDELAY"}, util.ServiceKeys...), util.MetaKeys...)...)
	return cfg, nil
}

// runOnce выполняет один цикл очистки по всем рабочим областям GSWORKSPACE и возвращает число
// ошибок. Параметры и подключения создаются заново в каждом цикле.
func runOnce(envFile string, dry bool) int {
	cfg, err := loadConfig(envFile)
	if err != nil {
		logf("[ОШИБКА] не удалось прочитать %s: %v", envFile, err)
		return 1
	}
	workspaces := util.ParseList(cfg["GSWORKSPACE"])
	if len(workspaces) == 0 {
		logf("[ОШИБКА] не задана переменная GSWORKSPACE (одна или несколько рабочих областей через запятую)")
		return 1
	}
	gs, err := NewGeoServer(cfg)
	if err != nil {
		logf("[ОШИБКА] %v", err)
		return 1
	}
	dataDir := cfg["GSDATADIR"]
	if dataDir == "" && isLocalAddress(gs.host) {
		dataDir = detectDataDir()
	}
	tun, err := NewTunnel(cfg)
	if err != nil {
		logf("[ОШИБКА] SSH-туннель: %v", err)
		return 1
	}
	defer tun.Close()
	pg := NewPG(cfg, tun)
	defer pg.Close()
	checker := NewSourceChecker(cfg, pg, dataDir)

	var catalog Catalog = &RestCatalog{gs}
	if cfg["GSSCHEMA"] == "" && cfg["GSDATABASE"] != "" {
		logf("[ПРЕДУПРЕЖДЕНИЕ] GSDATABASE задана, но GSSCHEMA пуста: каталог читается через REST, GSDATABASE игнорируется")
	}
	if schema := cfg["GSSCHEMA"]; schema != "" {
		// каталог JDBCConfig может лежать в отдельной БД (GSDATABASE), иначе - в PGDATABASE
		catalogPG := pg
		if db := cfg["GSDATABASE"]; db != "" && db != cfg["PGDATABASE"] {
			catalogPG = NewPGDatabase(cfg, db, tun)
			defer catalogPG.Close()
		}
		jc := NewJDBCCatalog(catalogPG, schema)
		if err := jc.Verify(); err != nil {
			logf("[ОШИБКА] JDBCConfig: %v", err)
			return 1
		}
		catalog = jc
	}

	mode := ""
	if dry {
		mode = " [DRY-RUN]"
	}
	logf("cleanerGS %s", util.Version())
	logf("GeoServer: %s, рабочие области: %s%s", gs.base, strings.Join(workspaces, ", "), mode)
	if tun != nil {
		logf("PostgreSQL: подключение через SSH-туннель %s", tun.Describe())
	}
	logf("Каталог: %s", catalog.Describe())

	meta, err := util.NewMetaStore("cleanerGS", cfg)
	if err != nil {
		logf("[ОШИБКА] хранилище метаданных: %v", err)
		return 1
	}
	logf("Метаданные удаляемых объектов: %s", meta.Describe())
	if !dry {
		// без записи метаданных ничего не удаляется: проверяем доступность до начала работы
		if err := meta.Check(); err != nil {
			logf("[ОШИБКА] %v", err)
			return 1
		}
	}

	var total stats
	for _, ws := range workspaces {
		if util.Stopping() {
			logf("[ОСТАНОВКА] запрошена остановка: рабочие области, начиная с %s, не обработаны", ws)
			break
		}
		if len(workspaces) > 1 {
			logf("=== Рабочая область: %s ===", ws)
		}
		st := cleanWorkspace(gs, catalog, checker, pg, meta, ws, dry)
		if len(workspaces) > 1 {
			logf("Итого по области %s: %s", ws, st)
		}
		total.add(st)
	}
	if len(workspaces) > 1 {
		logf("Итого по всем областям (%d): %s", len(workspaces), total)
	} else {
		logf("Итого: %s", total)
	}
	return total.errors
}

// cleanWorkspace выполняет проверку и очистку одной рабочей области.
func cleanWorkspace(gs *GeoServer, catalog Catalog, checker *SourceChecker, pg *PG, meta util.MetaStore, ws string, dry bool) stats {
	names, err := catalog.LayerNames(ws)
	if err != nil {
		logf("[ОШИБКА] рабочая область %s: не удалось получить список слоёв: %v", ws, err)
		return stats{errors: 1}
	}
	logf("Слоёв в рабочей области: %d", len(names))

	r := newRun(gs, catalog, checker, pg, meta, ws, dry)
	for i, name := range names {
		if util.Stopping() {
			logf("[ОСТАНОВКА] запрошена остановка: слои, начиная с %s (%d из %d), не обработаны", name, i+1, len(names))
			return r.st
		}
		r.processLayer(name)
	}
	// остановка между этапами безопасна: незавершённое доделает следующий проход
	for _, stage := range []func(){
		func() { r.cleanOrphans(names) },
		r.cleanGroups,
		r.retryPending,
		r.cleanMapLayers,
	} {
		if util.Stopping() {
			logf("[ОСТАНОВКА] запрошена остановка: оставшиеся этапы очистки пропущены")
			break
		}
		stage()
	}
	return r.st
}

func usage() {
	exe := filepath.Base(os.Args[0])
	fmt.Fprintf(os.Stderr, "%s\n\n", util.VersionString(exe))
	fmt.Fprintf(os.Stderr, `%[1]s - очистка GeoServer от слоёв с утраченными источниками данных.

Для каждого слоя каждой рабочей области из списка GSWORKSPACE проверяется, существует ли источник
данных (таблица PostGIS, файл, объект в S3/MinIO). Если источника нет И слой не
работает (пробный WMS GetMap завершается ошибкой), то:
  1. слой убирается из групп слоёв, в которые он входит;
  2. метаданные слоя сохраняются в ./deleted-layers/<слой>.json, слой удаляется;
  3. если в хранилище не осталось других слоёв, его метаданные сохраняются в
     ./deleted-data-sources/<хранилище>.json, и хранилище удаляется.
Слои с непроверяемым источником не затрагиваются. Если работоспособность слоя
определить не удалось (таймаут, сетевая ошибка), слой не удаляется.
Кроме того, доводится до конца прерванная очистка: удаляются ресурсы без слоя и
пустые хранилища (с файлом или объектом S3), источник которых утрачен.
При таймаутах и временных ошибках GeoServer запросы повторяются; после
неопределённого результата DELETE состояние объекта проверяется запросом GET.

После слоёв и хранилищ проверяются группы слоёв рабочей области: группа, в которой
нет реальных рабочих слоёв (с учётом вложенных групп), удаляется, метаданные
сохраняются в ./deleted-layers-group/<группа>.json. Неработающий слой, который
единственный в такой группе, удаляется после неё.
Затем проверяется таблица "map"."layer" в БД PGDATABASE: строки с workspace =
GSWORKSPACE, у которых слоя (или группы слоёв) name нет в GeoServer, дописываются
в ./deleted-map-layer/deleted.csv и удаляются из таблицы.

Использование:
  %[1]s --dry-run [--env-file ФАЙЛ]   показать, что было бы удалено (без изменений)
  %[1]s --run     [--env-file ФАЙЛ]   выполнить очистку
  %[1]s --version                     показать версию
  %[1]s -h | --help                   эта справка

Параметры:
  --run             выполнить очистку: удалить слои, хранилища, группы слоёв и строки map.layer
  --dry-run         только проверка, ничего не меняет и не сохраняет
  --env-file ФАЙЛ   файл с параметрами подключения (по умолчанию ./env.txt;
                    если нет в текущем каталоге - ищется рядом с программой)
  --once            выполнить один цикл, даже если задана CYCLEDELAY
  --version         показать версию и выйти

Параметры подключения (env.txt, переменные окружения имеют приоритет):
  GSHOSTADDR, GSPORT, GSUSER, GSPASSWORD                GeoServer
  GSWORKSPACE     рабочая область или список областей через запятую (ws1,ws2)
  CYCLEDELAY      повторять цикл с паузой: минуты или часы (30m, 2h); пусто - один запуск
  RUNASSERVICE    true - режим службы (Windows: служба SCM, Linux: демон под systemd);
                  режим работы (--run или --dry-run) задаётся параметрами запуска службы
  LOGFILE, LOGMAXMB   файл журнала и размер для ротации (по умолчанию 50 МБ; 0 - без ротации);
                  у службы Windows по умолчанию <каталог программы>\cleanerGS.log
  META_STORE      куда сохранять метаданные удаляемых объектов: local (по умолчанию, каталоги
                  deleted-*) или s3 (S3/MinIO: META_S3_ENDPOINT, META_S3_BUCKET=gs-gwc, отдельные ключи
                  META_S3_ACCESS_KEY и META_S3_SECRET_KEY, META_S3_REGION, META_S3_PATH_STYLE, META_S3_SSE;
                  префикс объектов cleanerGS/)
  WORKDIR         рабочий каталог (куда пишутся каталоги deleted-*); у службы Windows -
                  каталог программы
  PGHOSTADDR, PGPORT, PGDATABASE, PGUSER, PGPASSWORD    PostgreSQL/PostGIS
  GSSCHEMA        схема каталога JDBCConfig (пусто - каталог читается через REST)
  GSDATABASE      БД со схемой GSSCHEMA (пусто - PGDATABASE); тот же сервер и
                  учётные данные PGHOST/PGPORT/PGUSER/PGPASSWORD
  GSDATADIR       каталог данных GeoServer (для относительных путей file:)
  GSTIMEOUT       таймаут одного запроса к GeoServer, секунд (по умолчанию 120)
  GSRETRIES       число повторов при таймауте/сетевой ошибке (по умолчанию 2)
  GSRETRYDELAY    пауза между повторами, секунд (по умолчанию 5)
  TUNHOST, TUNPORT, TUNUSER, TUNPASSWORD
                  необязательно: подключение к PostgreSQL через SSH-туннель
                  (парольная аутентификация; TUNPORT по умолчанию 22). PGHOST/
                  PGHOSTADDR и PGPORT задаются так, как их видит SSH-сервер.
                  TUNHOSTKEY - отпечаток ключа сервера (SHA256:...) для проверки
  S3_ENDPOINT, S3_ACCESS_KEY, S3_SECRET_KEY, S3_REGION, S3_PATH_STYLE, S3_ALIAS
                  доступ к S3/MinIO (для растров в объектном хранилище)
`, exe)
}

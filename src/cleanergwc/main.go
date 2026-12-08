// cleanerGWC - удаляет из GeoWebCache слои, у которых нет исходного WMS-слоя в GeoServer.
//
// Для каждого слоя GeoWebCache берутся адреса WMS (wmsUrl) и имена исходных
// слоёв (wmsLayers). Если исходного слоя нет в GeoServer, то метаданные слоя
// GeoWebCache сохраняются в ./deleted-layers-gwc/<слой>.json, и слой удаляется.
//
// Параметры берутся из env.txt в текущем каталоге (переменные реального
// окружения имеют приоритет).
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"cleanergs/util"
)

const layersDir = "./deleted-layers-gwc"

var (
	logf   = util.Logf
	fatalf = util.Fatalf
)

func usage() {
	exe := filepath.Base(os.Args[0])
	fmt.Fprintf(os.Stderr, "%s\n\n", util.VersionString(exe))
	fmt.Fprintf(os.Stderr, `%[1]s - очистка GeoWebCache от слоёв без исходного WMS-слоя в GeoServer.

Для каждого слоя GeoWebCache проверяется, существует ли в GeoServer исходный
WMS-слой (пробный запрос GetMap по адресу wmsUrl слоя). Если исходного слоя нет:
  1. метаданные слоя GeoWebCache сохраняются в ./deleted-layers-gwc/<слой>.json;
  2. слой удаляется из GeoWebCache.
Если адрес WMS из слоя недоступен с этого хоста, проверка идёт через GeoServer из
GSHOST/GSHOSTADDR/GSPORT. Если слой не удалось проверить (GeoServer недоступен,
неясный ответ) или исходные слои найдены лишь частично, слой не затрагивается.

Использование:
  %[1]s --dry-run [--env-file ФАЙЛ]   показать, что было бы удалено (без изменений)
  %[1]s --run     [--env-file ФАЙЛ]   выполнить очистку
  %[1]s --version                     показать версию
  %[1]s -h | --help                   эта справка

Параметры:
  --run             выполнить очистку: удалить слои GeoWebCache
  --dry-run         только проверка, ничего не меняет и не сохраняет
  --env-file ФАЙЛ   файл с параметрами подключения (по умолчанию ./env.txt;
                    если нет в текущем каталоге - ищется рядом с программой)
  --once            выполнить один цикл, даже если задана CYCLEDELAY
  --version         показать версию и выйти

Параметры подключения (env.txt, переменные окружения имеют приоритет):
  CYCLEDELAY      повторять цикл с паузой: минуты или часы (30m, 2h); пусто - один запуск
  RUNASSERVICE    true - режим службы (Windows: служба SCM, Linux: демон под systemd);
                  режим работы (--run или --dry-run) задаётся параметрами запуска службы
  LOGFILE, LOGMAXMB   файл журнала и размер для ротации (по умолчанию 50 МБ; 0 - без ротации);
                  у службы Windows по умолчанию <каталог программы>\cleanerGWC.log
  META_STORE      куда сохранять метаданные удаляемых объектов: local (по умолчанию, каталоги
                  deleted-*) или s3 (S3/MinIO: META_S3_ENDPOINT, META_S3_BUCKET=gs-gwc, отдельные ключи
                  META_S3_ACCESS_KEY и META_S3_SECRET_KEY, META_S3_REGION, META_S3_PATH_STYLE, META_S3_SSE;
                  префикс объектов cleanerGWC/)
  WORKDIR         рабочий каталог (куда пишутся каталоги deleted-*); у службы Windows -
                  каталог программы
  GWCHOST         хост GeoWebCache
  GWCHOSTADDR     адрес GeoWebCache (используется, если GWCHOST не задан)
  GWCPORT         порт GeoWebCache (по умолчанию 8080)
  GWCUSER         пользователь GeoWebCache
  GWCPASSWORD     пароль пользователя GeoWebCache
  GWCSCHEME, GWCPATH   необязательно: http/https (http), путь (/geowebcache)
  GSHOST, GSHOSTADDR, GSPORT, GSUSER, GSPASSWORD
                  необязательно: GeoServer. Учётные данные используются для проверки
                  слоёв, если wmsUrl слоя указывает на этот GeoServer, а в слое
                  GeoWebCache логин/пароль не заданы. Если адрес из wmsUrl недоступен
                  с этого хоста (например, внутренний адрес k8s), проверка выполняется
                  через GeoServer GSHOST/GSHOSTADDR:GSPORT (путь wmsUrl сохраняется)
`, exe)
}

type stats struct{ removed, kept, unknown, errors int }

func main() {
	run := flag.Bool("run", false, "выполнить очистку (удаление слоёв GeoWebCache)")
	dryRun := flag.Bool("dry-run", false, "только показать, что было бы удалено; ничего не меняет")
	envFile := flag.String("env-file", "env.txt", "файл с параметрами подключения")
	once := flag.Bool("once", false, "выполнить один цикл, даже если задана CYCLEDELAY")
	showVersion := flag.Bool("version", false, "показать версию и выйти")
	flag.Usage = usage
	flag.Parse()

	if *showVersion {
		fmt.Println(util.VersionString("cleanerGWC"))
		return
	}
	if flag.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "Неизвестный аргумент: %s\n\n", flag.Arg(0))
		usage()
		os.Exit(2)
	}
	os.Exit(util.Program{
		Name: "cleanerGWC", EnvFile: *envFile, Run: *run, Dry: *dryRun, Once: *once,
		HaveFlags: flag.NFlag() > 0, Usage: usage, LoadConfig: loadConfig, RunOnce: runOnce,
	}.Execute())
}

func loadConfig(envFile string) (map[string]string, error) {
	cfg, err := util.LoadEnv(util.ResolveEnvFile(envFile))
	if err != nil {
		return nil, err
	}
	util.OverrideFromOS(cfg, append(append([]string{"GWCSCHEME", "GWCPATH", "GWCPORT", "GWCUSER", "GWCPASSWORD",
		"GSHOST", "GSHOSTADDR", "GSPORT", "GSSCHEME", "GSUSER", "GSPASSWORD", "CYCLEDELAY"}, util.ServiceKeys...), util.MetaKeys...)...)
	return cfg, nil
}

// runOnce выполняет один цикл проверки слоёв GeoWebCache и возвращает число ошибок.
// Параметры, подключение и кэш проверок создаются заново в каждом цикле.
func runOnce(envFile string, dry bool) int {
	cfg, err := loadConfig(envFile)
	if err != nil {
		logf("[ОШИБКА] не удалось прочитать %s: %v", envFile, err)
		return 1
	}
	gwc, err := NewGWC(cfg)
	if err != nil {
		logf("[ОШИБКА] %v", err)
		return 1
	}
	prober := NewProber(cfg)

	mode := ""
	if dry {
		mode = " [DRY-RUN]"
	}
	logf("cleanerGWC %s", util.Version())
	logf("GeoWebCache: %s%s", gwc.base, mode)
	meta, err := util.NewMetaStore("cleanerGWC", cfg)
	if err != nil {
		logf("[ОШИБКА] хранилище метаданных: %v", err)
		return 1
	}
	logf("Метаданные удаляемых слоёв: %s", meta.Describe())
	if !dry {
		// без записи метаданных ничего не удаляется: проверяем доступность до начала работы
		if err := meta.Check(); err != nil {
			logf("[ОШИБКА] %v", err)
			return 1
		}
	}
	names, err := gwc.LayerNames()
	if err != nil {
		logf("[ОШИБКА] не удалось получить список слоёв: %v", err)
		return 1
	}
	sort.Strings(names)
	logf("Слоёв в GeoWebCache: %d", len(names))

	var st stats
	for i, name := range names {
		if util.Stopping() {
			logf("[ОСТАНОВКА] запрошена остановка: слои, начиная с %s (%d из %d), не обработаны", name, i+1, len(names))
			break
		}
		processLayer(gwc, prober, meta, name, dry, &st)
	}
	logf("Итого: удалено слоёв %d, оставлено %d, не проверено %d, ошибок %d",
		st.removed, st.kept, st.unknown, st.errors)
	return st.errors
}

func strList(v any) []string {
	switch x := v.(type) {
	case string:
		return []string{x}
	case []any:
		var out []string
		for _, e := range x {
			if s, ok := e.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

func processLayer(gwc *GWC, prober *Prober, meta util.MetaStore, name string, dry bool, st *stats) {
	raw, doc, err := gwc.Layer(name)
	if err != nil {
		logf("[ОШИБКА] %s: %v", name, err)
		st.errors++
		return
	}
	wl, ok := doc["wmsLayer"].(map[string]any)
	if !ok {
		logf("[ПРОПУСК] %s: не WMS-слой (источник не проверяется)", name)
		st.unknown++
		return
	}
	urls := strList(wl["wmsUrl"])
	var sources []string
	for _, s := range strings.Split(fmt.Sprint(orEmpty(wl["wmsLayers"])), ",") {
		if s = strings.TrimSpace(s); s != "" {
			sources = append(sources, s)
		}
	}
	if len(urls) == 0 || len(sources) == 0 {
		logf("[ПРОПУСК] %s: в слое не заданы wmsUrl/wmsLayers", name)
		st.unknown++
		return
	}
	user, _ := wl["httpUsername"].(string)
	pass, _ := wl["httpPassword"].(string)

	var missing, existing, undetermined []string
	var details []string
	for _, src := range sources {
		// слой существует, если его видит хотя бы один из адресов WMS
		state, detail := stMissing, ""
		for _, u := range urls {
			s, d := prober.Check(u, src, user, pass)
			switch {
			case s == stExists:
				state, detail = stExists, d
			case s == stUnknown && state != stExists:
				state, detail = stUnknown, d
			case s == stMissing && state == stMissing:
				detail = d
			}
			if state == stExists {
				break
			}
		}
		switch state {
		case stExists:
			existing = append(existing, src)
		case stMissing:
			missing = append(missing, src)
			details = append(details, fmt.Sprintf("%s: %s", src, detail))
		default:
			undetermined = append(undetermined, src)
			details = append(details, fmt.Sprintf("%s: %s", src, detail))
		}
	}

	switch {
	case len(undetermined) > 0:
		logf("[ОШИБКА] %s: не удалось проверить исходный слой (%s)", name, strings.Join(details, "; "))
		st.errors++
		return
	case len(missing) == 0:
		logf("[OK] %s: исходный WMS-слой существует (%s)", name, strings.Join(existing, ", "))
		st.kept++
		return
	case len(existing) > 0:
		logf("[ПРОПУСК] %s: исходные слои найдены частично (нет: %s; есть: %s)",
			name, strings.Join(missing, ", "), strings.Join(existing, ", "))
		st.unknown++
		return
	}

	logf("[УДАЛЕНИЕ] %s: нет исходного WMS-слоя в GeoServer (%s)", name, strings.Join(details, "; "))
	if dry {
		logf("    (dry-run) сохранить метаданные в %s, удалить слой из GeoWebCache", layersDir)
		return
	}
	_, hasPwd := wl["httpPassword"]
	p, err := meta.SaveJSON(layersDir, "", name, json.RawMessage(raw), hasPwd)
	if err == nil {
		logf("    метаданные слоя: %s", p)
		err = gwc.Delete(name)
	}
	if err != nil {
		logf("[ОШИБКА] %s: %v", name, err)
		st.errors++
		return
	}
	logf("    слой удалён из GeoWebCache")
	st.removed++
}

func orEmpty(v any) any {
	if v == nil {
		return ""
	}
	return v
}

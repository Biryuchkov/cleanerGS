package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"cleanergs/util"
)

type Doc struct {
	Raw json.RawMessage
	V   map[string]any
}

type GeoServer struct {
	host, base, user, pass string
	hc                     *http.Client
	retries                int           // число повторов после первой попытки
	delay                  time.Duration // пауза между попытками
}

// Значения по умолчанию: GSTIMEOUT (секунды), GSRETRIES, GSRETRYDELAY (секунды).
const (
	defaultTimeout = 120
	defaultRetries = 2
	defaultDelay   = 5
)

func intCfg(cfg map[string]string, key string, def int) int {
	if v := strings.TrimSpace(cfg[key]); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			return n
		}
		logf("[ПРЕДУПРЕЖДЕНИЕ] %s=%q не число >= 0, используется %d", key, v, def)
	}
	return def
}

func NewGeoServer(cfg map[string]string) (*GeoServer, error) {
	host := firstNonEmpty(cfg["GSHOST"], cfg["GSHOSTADDR"])
	if host == "" {
		return nil, fmt.Errorf("не задан GSHOST/GSHOSTADDR")
	}
	path := strings.TrimRight(firstNonEmpty(cfg["GSPATH"], "/geoserver"), "/")
	timeout := intCfg(cfg, "GSTIMEOUT", defaultTimeout)
	if timeout == 0 {
		timeout = defaultTimeout
	}
	return &GeoServer{
		host: host,
		base: fmt.Sprintf("%s://%s:%s%s", firstNonEmpty(cfg["GSSCHEME"], "http"), host,
			firstNonEmpty(cfg["GSPORT"], "8080"), path),
		user:    cfg["GSUSER"],
		pass:    cfg["GSPASSWORD"],
		hc:      &http.Client{Timeout: time.Duration(timeout) * time.Second},
		retries: intCfg(cfg, "GSRETRIES", defaultRetries),
		delay:   time.Duration(intCfg(cfg, "GSRETRYDELAY", defaultDelay)) * time.Second,
	}, nil
}

var (
	firstNonEmpty = util.FirstNonEmpty
	esc           = util.Esc
	truncate      = util.Truncate
)

// StatusError - ответ GeoServer с неуспешным HTTP-статусом.
type StatusError struct {
	Op   string
	Code int
	Body string
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("%s: HTTP %d %s", e.Op, e.Code, e.Body)
}

func transientStatus(code int) bool {
	switch code {
	case 408, 429, 502, 503, 504:
		return true
	}
	return false
}

// transient: ошибка может быть временной (сеть, таймаут, 502/503/504, 408, 429).
func transient(err error) bool {
	var se *StatusError
	if errors.As(err, &se) {
		return transientStatus(se.Code)
	}
	var ue *url.Error
	return errors.As(err, &ue)
}

// withRetry повторяет операцию при временных ошибках.
func (g *GeoServer) withRetry(what string, op func() error) error {
	var err error
	for attempt := 0; ; attempt++ {
		if err = op(); err == nil || !transient(err) || attempt >= g.retries {
			return err
		}
		logf("    %s: %v; повтор %d из %d через %s", what, shortErr(err), attempt+1, g.retries, g.delay)
		time.Sleep(g.delay)
	}
}

func shortErr(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}

func (g *GeoServer) request(method, u, accept string) (*http.Response, error) {
	req, err := http.NewRequest(method, u, nil)
	if err != nil {
		return nil, err
	}
	req.SetBasicAuth(g.user, g.pass)
	req.Header.Set("Accept", accept)
	return g.hc.Do(req)
}

// Get возвращает JSON по относительному REST-пути; nil при 404.
// Временные ошибки (таймаут, 502/503/504) повторяются.
func (g *GeoServer) Get(restPath string) (*Doc, error) {
	var doc *Doc
	err := g.withRetry("GET "+restPath, func() error {
		resp, err := g.request("GET", g.base+"/rest/"+restPath+".json", "application/json")
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			return &url.Error{Op: "GET", URL: restPath, Err: err}
		}
		if resp.StatusCode == http.StatusNotFound {
			doc = nil
			return nil
		}
		if resp.StatusCode/100 != 2 {
			return &StatusError{"GET " + restPath, resp.StatusCode, truncate(strings.TrimSpace(string(body)), 300)}
		}
		d := &Doc{Raw: body}
		if err := json.Unmarshal(body, &d.V); err != nil {
			return fmt.Errorf("GET %s: некорректный JSON: %w", restPath, err)
		}
		doc = d
		return nil
	})
	return doc, err
}

func (g *GeoServer) putJSON(restPath string, body []byte) error {
	return g.withRetry("PUT "+restPath, func() error {
		req, err := http.NewRequest("PUT", g.base+"/rest/"+restPath, bytes.NewReader(body))
		if err != nil {
			return err
		}
		req.SetBasicAuth(g.user, g.pass)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		resp, err := g.hc.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode/100 != 2 {
			b, _ := io.ReadAll(resp.Body)
			return &StatusError{"PUT " + restPath, resp.StatusCode, truncate(strings.TrimSpace(string(b)), 300)}
		}
		return nil
	})
}

// ErrLastMember - слой нельзя убрать из группы, потому что он в ней единственный
// (GeoServer не допускает пустых групп).
var ErrLastMember = errors.New("слой - единственный участник группы")

// RemoveFromLayerGroup убирает слой member (имя вида "ws:слой") из группы слоёв по REST-пути
// groupPath: читает группу, удаляет слой из publishables и styles и записывает группу обратно (PUT).
// Если слоя в группе уже нет, ничего не делает. Операция идемпотентна и повторяется при временных ошибках.
func (g *GeoServer) RemoveFromLayerGroup(groupPath, member string) error {
	doc, err := g.Get(groupPath)
	if err != nil {
		return err
	}
	if doc == nil {
		return nil // группа уже удалена
	}
	lg := doc.inner()
	pubWrap := asMap(lg["publishables"])
	pubs := asList(pubWrap["published"])
	idx := -1
	for i, p := range pubs {
		if pm := asMap(p); pm["@type"] == "layer" && pm["name"] == member {
			idx = i
			break
		}
	}
	if idx < 0 {
		return nil
	}
	if len(pubs) <= 1 {
		return ErrLastMember
	}
	drop := func(l []any) []any { return append(append([]any{}, l[:idx]...), l[idx+1:]...) }
	pubWrap["published"] = drop(pubs)
	if stWrap := asMap(lg["styles"]); stWrap != nil {
		if st := asList(stWrap["style"]); len(st) == len(pubs) {
			stWrap["style"] = drop(st)
		}
	}
	body, err := json.Marshal(doc.V)
	if err != nil {
		return err
	}
	return g.putJSON(groupPath, body)
}

func (g *GeoServer) deleteOnce(restPath string, recurse bool) error {
	u := g.base + "/rest/" + restPath
	if recurse {
		u += "?recurse=true"
	}
	resp, err := g.request("DELETE", u, "application/json")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		body, _ := io.ReadAll(resp.Body)
		return &StatusError{"DELETE " + restPath, resp.StatusCode, truncate(strings.TrimSpace(string(body)), 300)}
	}
	return nil
}

// Delete удаляет объект по REST-пути. После таймаута или временной ошибки результат
// неизвестен (GeoServer мог выполнить удаление), поэтому состояние проверяется GET-ом:
// объект исчез - успех, остался - DELETE повторяется. 404 считается успехом.
func (g *GeoServer) Delete(restPath string, recurse bool) error {
	var last error
	for attempt := 0; attempt <= g.retries; attempt++ {
		err := g.deleteOnce(restPath, recurse)
		var se *StatusError
		if err == nil || (errors.As(err, &se) && se.Code == http.StatusNotFound) {
			return nil
		}
		if !transient(err) {
			return err
		}
		last = err
		logf("    %v; проверяю, удалён ли объект", shortErr(err))
		time.Sleep(g.delay)
		doc, gerr := g.Get(restPath)
		if gerr == nil && doc == nil {
			logf("    удаление подтверждено проверкой")
			return nil
		}
		if gerr != nil {
			logf("    состояние объекта проверить не удалось: %v", shortErr(gerr))
		}
	}
	return fmt.Errorf("не удалось подтвердить удаление %s после %d попыток (последняя ошибка: %v); проверьте объект вручную",
		restPath, g.retries+1, shortErr(last))
}

var tagRe = regexp.MustCompile(`<[^>]+>`)

// Результаты пробного WMS-запроса.
const (
	wmsWorks   = iota // вернулось изображение
	wmsBroken         // GeoServer ответил ошибкой слоя (ServiceException и т.п.)
	wmsUnknown        // ответа по существу нет: сеть, таймаут, 401/403/404, 502/503/504
)

// LayerWorks выполняет пробный WMS GetMap по границам слоя (lat/lon). Таймауты и
// сетевые ошибки повторяются и не считаются признаком неработающего слоя.
func (g *GeoServer) LayerWorks(ws, layer string, bb *[4]float64) (int, string) {
	minx, miny, maxx, maxy := -180.0, -90.0, 180.0, 90.0
	if bb != nil && bb[2] > bb[0] && bb[3] > bb[1] {
		minx, miny, maxx, maxy = bb[0], bb[1], bb[2], bb[3]
	}
	q := url.Values{
		"service": {"WMS"}, "version": {"1.1.1"}, "request": {"GetMap"},
		"layers": {ws + ":" + layer}, "styles": {""}, "srs": {"EPSG:4326"},
		"bbox":  {fmt.Sprintf("%v,%v,%v,%v", minx, miny, maxx, maxy)},
		"width": {"64"}, "height": {"64"}, "format": {"image/png"},
		"exceptions": {"application/vnd.ogc.se_xml"},
	}
	target := g.base + "/" + esc(ws) + "/wms?" + q.Encode()

	state, detail := wmsUnknown, ""
	for attempt := 0; attempt <= g.retries; attempt++ {
		retry := false
		state, detail, retry = g.probeOnce(target)
		if !retry || attempt >= g.retries {
			break
		}
		logf("    пробный WMS-запрос: %s; повтор %d из %d через %s", detail, attempt+1, g.retries, g.delay)
		time.Sleep(g.delay)
	}
	return state, detail
}

func (g *GeoServer) probeOnce(target string) (state int, detail string, retry bool) {
	resp, err := g.request("GET", target, "*/*")
	if err != nil {
		return wmsUnknown, "запрос не выполнен: " + shortErr(err).Error(), true
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return wmsUnknown, "ответ не получен полностью: " + err.Error(), true
	}
	if resp.StatusCode/100 == 2 && strings.HasPrefix(resp.Header.Get("Content-Type"), "image/") {
		return wmsWorks, "", false
	}
	text := strings.Join(strings.Fields(html.UnescapeString(tagRe.ReplaceAllString(string(body), " "))), " ")
	detail = fmt.Sprintf("HTTP %d: %s", resp.StatusCode, truncate(text, 300))
	switch resp.StatusCode {
	case 401, 403, 404:
		return wmsUnknown, detail, false
	}
	if transientStatus(resp.StatusCode) {
		return wmsUnknown, detail, true
	}
	return wmsBroken, detail, false
}

func num(v any) *float64 {
	switch x := v.(type) {
	case float64:
		return &x
	case string:
		if f, err := strconv.ParseFloat(x, 64); err == nil {
			return &f
		}
	}
	return nil
}

// asList приводит значение JSON (список, одиночный объект или пусто) к списку.
func asList(v any) []any {
	switch x := v.(type) {
	case []any:
		return x
	case map[string]any:
		return []any{x}
	}
	return nil
}

func asMap(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

// inner возвращает содержимое единственного корневого ключа документа.
func (d *Doc) inner() map[string]any {
	for _, v := range d.V {
		return asMap(v)
	}
	return nil
}

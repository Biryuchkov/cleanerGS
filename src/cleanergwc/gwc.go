package main

import (
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"cleanergs/util"
)

// GWC - клиент REST API GeoWebCache.
type GWC struct {
	base, user, pass string
	hc               *http.Client
}

func NewGWC(cfg map[string]string) (*GWC, error) {
	host := util.FirstNonEmpty(cfg["GWCHOST"], cfg["GWCHOSTADDR"])
	if host == "" {
		return nil, fmt.Errorf("не задан GWCHOST/GWCHOSTADDR")
	}
	port := util.FirstNonEmpty(cfg["GWCPORT"], "8080")
	path := strings.TrimRight(util.FirstNonEmpty(cfg["GWCPATH"], "/geowebcache"), "/")
	return &GWC{
		base: fmt.Sprintf("%s://%s:%s%s", util.FirstNonEmpty(cfg["GWCSCHEME"], "http"), host, port, path),
		user: cfg["GWCUSER"],
		pass: cfg["GWCPASSWORD"],
		hc:   &http.Client{Timeout: 60 * time.Second},
	}, nil
}

func (g *GWC) do(method, rest string) (*http.Response, error) {
	req, err := http.NewRequest(method, g.base+"/rest/"+rest, nil)
	if err != nil {
		return nil, err
	}
	req.SetBasicAuth(g.user, g.pass)
	req.Header.Set("Accept", "application/json")
	return g.hc.Do(req)
}

func (g *GWC) LayerNames() ([]string, error) {
	resp, err := g.do("GET", "layers.json")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("GET layers: HTTP %d %s", resp.StatusCode, util.Truncate(strings.TrimSpace(string(body)), 300))
	}
	var raw []any
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("неожиданный ответ GeoWebCache на список слоёв: %w", err)
	}
	names := make([]string, 0, len(raw))
	for _, v := range raw {
		names = append(names, fmt.Sprint(v))
	}
	return names, nil
}

// Layer возвращает конфигурацию слоя (сырой JSON и разобранный).
func (g *GWC) Layer(name string) (json.RawMessage, map[string]any, error) {
	resp, err := g.do("GET", "layers/"+util.Esc(name)+".json")
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode/100 != 2 {
		return nil, nil, fmt.Errorf("GET layers/%s: HTTP %d %s", name, resp.StatusCode, util.Truncate(strings.TrimSpace(string(body)), 300))
	}
	var doc map[string]any
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, nil, fmt.Errorf("некорректный JSON слоя %s: %w", name, err)
	}
	return body, doc, nil
}

func (g *GWC) Delete(name string) error {
	resp, err := g.do("DELETE", "layers/"+util.Esc(name))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("DELETE layers/%s: HTTP %d %s", name, resp.StatusCode, util.Truncate(strings.TrimSpace(string(body)), 300))
	}
	return nil
}

const (
	stExists  = "exists"
	stMissing = "missing"
	stUnknown = "unknown"
)

type probeKey struct{ url, layer, user string }

// Prober проверяет существование WMS-слоя пробным GetMap 1x1: GeoServer отвечает
// ServiceException code="LayerNotDefined", если слоя (или группы слоёв) нет.
type Prober struct {
	cfg   map[string]string
	hc    *http.Client
	cache map[probeKey][2]string
}

func NewProber(cfg map[string]string) *Prober {
	return &Prober{cfg: cfg, hc: &http.Client{Timeout: 60 * time.Second}, cache: map[probeKey][2]string{}}
}

// isGeoServerHost: адрес совпадает с GeoServer из env.txt (GSHOST/GSHOSTADDR/GSPORT).
func (p *Prober) isGeoServerHost(u *url.URL) bool {
	h := strings.ToLower(u.Hostname())
	if h == "" || (h != strings.ToLower(p.cfg["GSHOST"]) && h != strings.ToLower(p.cfg["GSHOSTADDR"])) {
		return false
	}
	if gp := p.cfg["GSPORT"]; gp != "" {
		port := u.Port()
		if port == "" {
			port = map[string]string{"http": "80", "https": "443"}[u.Scheme]
		}
		return port == gp
	}
	return true
}

var (
	tagRe    = regexp.MustCompile(`<[^>]+>`)
	notDefRe = regexp.MustCompile(`code\s*=\s*"LayerNotDefined"`)
	exceptRe = regexp.MustCompile(`<ServiceException`)
)

// geoServerHost возвращает адрес GeoServer из GSHOST/GSHOSTADDR/GSPORT (пусто, если не задан).
func (p *Prober) geoServerHost() string {
	host := util.FirstNonEmpty(p.cfg["GSHOST"], p.cfg["GSHOSTADDR"])
	if host == "" {
		return ""
	}
	return net.JoinHostPort(host, util.FirstNonEmpty(p.cfg["GSPORT"], "8080"))
}

func buildProbeURL(u *url.URL, layer string) string {
	c := *u
	q := c.Query()
	for k, v := range map[string]string{
		"service": "WMS", "version": "1.1.1", "request": "GetMap", "layers": layer, "styles": "",
		"srs": "EPSG:4326", "bbox": "0,0,1,1", "width": "1", "height": "1",
		"format": "image/png", "exceptions": "application/vnd.ogc.se_xml",
	} {
		q.Set(k, v)
	}
	c.RawQuery = q.Encode()
	return c.String()
}

// Check возвращает состояние слоя layer на WMS wmsURL и пояснение.
// layerUser/layerPass - учётные данные из конфигурации слоя GeoWebCache.
//
// Если адрес из wmsUrl недоступен с этого хоста (например, внутреннее имя сервиса в k8s: не
// разрешается имя, нет соединения, таймаут), запрос повторяется к GeoServer, заданному
// переменными GSHOST/GSHOSTADDR/GSPORT (путь и параметры wmsUrl сохраняются).
func (p *Prober) Check(wmsURL, layer, layerUser, layerPass string) (string, string) {
	u, err := url.Parse(strings.TrimSpace(wmsURL))
	if err != nil || u.Host == "" {
		return stUnknown, fmt.Sprintf("некорректный wmsUrl %q", wmsURL)
	}
	user, pass, who := p.credentials(u, layerUser, layerPass)
	key := probeKey{u.String(), layer, user}
	if r, ok := p.cache[key]; ok {
		return r[0], r[1]
	}

	state, detail, netErr := p.probe(buildProbeURL(u, layer), user, pass)
	detail += " (" + who + ")"
	if state == stUnknown && netErr {
		if gs := p.geoServerHost(); gs != "" && !strings.EqualFold(gs, u.Host) {
			alt := *u
			alt.Host = gs
			if sch := p.cfg["GSSCHEME"]; sch != "" {
				alt.Scheme = sch
			}
			auser, apass, awho := p.credentials(&alt, layerUser, layerPass)
			s2, d2, _ := p.probe(buildProbeURL(&alt, layer), auser, apass)
			state = s2
			detail = fmt.Sprintf("%s (%s); адрес wmsUrl %s недоступен, проверено через GeoServer %s из GSHOST/GSHOSTADDR/GSPORT",
				d2, awho, u.Host, gs)
		}
	}
	p.cache[key] = [2]string{state, detail}
	return state, detail
}

// credentials выбирает учётные данные для запроса к WMS по адресу u.
func (p *Prober) credentials(u *url.URL, layerUser, layerPass string) (user, pass, who string) {
	switch {
	case layerUser != "":
		return layerUser, layerPass, "с учётными данными слоя"
	case p.isGeoServerHost(u) && p.cfg["GSUSER"] != "":
		return p.cfg["GSUSER"], p.cfg["GSPASSWORD"], "с учётными данными GeoServer"
	}
	return "", "", "анонимно"
}

// probe выполняет пробный GetMap; netErr - запрос не дошёл до сервера (имя, соединение, таймаут).
func (p *Prober) probe(target, user, pass string) (state, detail string, netErr bool) {
	req, err := http.NewRequest("GET", target, nil)
	if err != nil {
		return stUnknown, err.Error(), false
	}
	if user != "" {
		req.SetBasicAuth(user, pass)
	}
	req.Header.Set("Accept", "*/*")
	resp, err := p.hc.Do(req)
	if err != nil {
		if ue, ok := err.(*url.Error); ok {
			err = ue.Err
		}
		return stUnknown, "запрос не выполнен: " + err.Error(), true
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode/100 == 2 && strings.HasPrefix(resp.Header.Get("Content-Type"), "image/") {
		return stExists, "слой найден", false
	}
	text := string(body)
	switch {
	case notDefRe.MatchString(text):
		msg := strings.Join(strings.Fields(html.UnescapeString(tagRe.ReplaceAllString(text, " "))), " ")
		if i := strings.Index(msg, "Could not find"); i >= 0 {
			msg = msg[i:]
		}
		return stMissing, util.Truncate(msg, 200), false
	case resp.StatusCode/100 == 2 && exceptRe.MatchString(text):
		return stExists, "слой найден, но GetMap завершился ошибкой", false
	}
	return stUnknown, fmt.Sprintf("неопределённый ответ WMS: HTTP %d", resp.StatusCode), false
}

package main

import (
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// fakeGeoServer отвечает изображением для слоя "ws:ok" и LayerNotDefined для остальных.
func fakeGeoServer(t *testing.T) (*httptest.Server, *[]string) {
	var mu sync.Mutex
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path+"?layers="+r.URL.Query().Get("layers"))
		mu.Unlock()
		if r.URL.Query().Get("layers") == "ws:ok" {
			w.Header().Set("Content-Type", "image/png")
			w.Write([]byte("png"))
			return
		}
		w.Header().Set("Content-Type", "application/vnd.ogc.se_xml")
		w.Write([]byte(`<ServiceExceptionReport><ServiceException code="LayerNotDefined" locator="layers">
 Could not find layer ` + r.URL.Query().Get("layers") + `</ServiceException></ServiceExceptionReport>`))
	}))
	t.Cleanup(srv.Close)
	return srv, &paths
}

func gsCfg(srv *httptest.Server) map[string]string {
	host, port, _ := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))
	return map[string]string{"GSHOSTADDR": host, "GSPORT": port}
}

// адрес, на котором никто не слушает: имитирует внутренний адрес k8s, недоступный с этого хоста
const unreachableWMS = "http://127.0.0.1:1/geoserver/wms"

func TestUnreachableWMSUsesConfiguredGeoServer(t *testing.T) {
	srv, paths := fakeGeoServer(t)
	p := NewProber(gsCfg(srv))

	state, detail := p.Check(unreachableWMS, "ws:ok", "", "")
	if state != stExists || !strings.Contains(detail, "GSHOST/GSHOSTADDR/GSPORT") {
		t.Errorf("существующий слой: state=%s detail=%s", state, detail)
	}
	state, _ = p.Check(unreachableWMS, "ws:gone", "", "")
	if state != stMissing {
		t.Errorf("отсутствующий слой: state=%s", state)
	}
	for _, got := range *paths {
		if !strings.HasPrefix(got, "/geoserver/wms?") {
			t.Errorf("путь wmsUrl не сохранён: %s", got)
		}
	}
}

func TestUnreachableWMSWithoutGeoServerSettings(t *testing.T) {
	state, detail := NewProber(map[string]string{}).Check(unreachableWMS, "ws:ok", "", "")
	if state != stUnknown || !strings.Contains(detail, "запрос не выполнен") {
		t.Errorf("state=%s detail=%s", state, detail)
	}
}

func TestReachableWMSIsNotRedirected(t *testing.T) {
	wms, wmsPaths := fakeGeoServer(t) // адрес из wmsUrl доступен
	other, otherPaths := fakeGeoServer(t)
	p := NewProber(gsCfg(other))

	state, detail := p.Check(wms.URL+"/geoserver/wms", "ws:ok", "", "")
	if state != stExists || strings.Contains(detail, "GSHOST") {
		t.Errorf("state=%s detail=%s", state, detail)
	}
	if len(*wmsPaths) != 1 || len(*otherPaths) != 0 {
		t.Errorf("запросы: wmsUrl=%d, GeoServer из env=%d", len(*wmsPaths), len(*otherPaths))
	}
}

func TestFallbackUsesGeoServerCredentials(t *testing.T) {
	var gotUser string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotUser, _, _ = r.BasicAuth()
		w.Header().Set("Content-Type", "image/png")
		w.Write([]byte("png"))
	}))
	defer srv.Close()
	cfg := gsCfg(srv)
	cfg["GSUSER"], cfg["GSPASSWORD"] = "admin", "pw"
	if state, _ := NewProber(cfg).Check(unreachableWMS, "ws:ok", "", ""); state != stExists {
		t.Fatalf("state=%s", state)
	}
	if gotUser != "admin" {
		t.Errorf("к GeoServer из env должны уходить его учётные данные, получено %q", gotUser)
	}
}

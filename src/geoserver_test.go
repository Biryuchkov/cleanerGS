package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func testGS(srv *httptest.Server) *GeoServer {
	return &GeoServer{
		base: srv.URL + "/geoserver", hc: &http.Client{Timeout: 150 * time.Millisecond},
		retries: 2, delay: 5 * time.Millisecond,
	}
}

// hang держит соединение, пока клиент не оборвёт его по таймауту.
func hang(r *http.Request) { <-r.Context().Done() }

func TestDeleteConfirmedAfterTimeout(t *testing.T) {
	var deleted atomic.Bool
	var deletes atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case "DELETE":
			deletes.Add(1)
			deleted.Store(true) // GeoServer удалил, но ответ не дошёл
			hang(r)
		case "GET":
			if deleted.Load() {
				http.NotFound(w, r)
				return
			}
			w.Write([]byte(`{"layer":{}}`))
		}
	}))
	defer srv.Close()
	if err := testGS(srv).Delete("workspaces/w/layers/x", false); err != nil {
		t.Fatalf("ожидался успех (удаление подтверждено), получено: %v", err)
	}
	if n := deletes.Load(); n != 1 {
		t.Errorf("DELETE выполнен %d раз, ожидался 1", n)
	}
}

func TestDeleteRetriedWhenObjectRemains(t *testing.T) {
	var deleted atomic.Bool
	var deletes atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case "DELETE":
			if deletes.Add(1) == 1 {
				hang(r) // первый запрос потерян, объект остался
				return
			}
			deleted.Store(true)
		case "GET":
			if deleted.Load() {
				http.NotFound(w, r)
				return
			}
			w.Write([]byte(`{"layer":{}}`))
		}
	}))
	defer srv.Close()
	if err := testGS(srv).Delete("workspaces/w/layers/x", false); err != nil {
		t.Fatal(err)
	}
	if n := deletes.Load(); n != 2 {
		t.Errorf("DELETE выполнен %d раз, ожидалось 2", n)
	}
}

func TestDeleteGivesUpWhenStateUnknown(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hang(r) }))
	defer srv.Close()
	err := testGS(srv).Delete("workspaces/w/layers/x", false)
	if err == nil || !strings.Contains(err.Error(), "проверьте объект вручную") {
		t.Fatalf("ожидалась ошибка с неопределённым состоянием, получено: %v", err)
	}
}

func TestDeleteStatuses(t *testing.T) {
	for code, wantErr := range map[int]bool{200: false, 404: false, 403: true, 500: true} {
		var n atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n.Add(1)
			w.WriteHeader(code)
		}))
		err := testGS(srv).Delete("workspaces/w/layers/x", false)
		srv.Close()
		if (err != nil) != wantErr {
			t.Errorf("HTTP %d: err=%v, wantErr=%v", code, err, wantErr)
		}
		if n.Load() != 1 {
			t.Errorf("HTTP %d: запросов %d, повторов быть не должно", code, n.Load())
		}
	}
}

func TestGetRetriesOnTransientErrors(t *testing.T) {
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch n.Add(1) {
		case 1:
			hang(r)
		case 2:
			w.WriteHeader(503)
		default:
			w.Write([]byte(`{"a":{}}`))
		}
	}))
	defer srv.Close()
	doc, err := testGS(srv).Get("workspaces")
	if err != nil || doc == nil {
		t.Fatalf("doc=%v err=%v", doc, err)
	}
	if n.Load() != 3 {
		t.Errorf("запросов %d, ожидалось 3", n.Load())
	}
}

func TestLayerWorksTimeoutIsUnknown(t *testing.T) {
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { n.Add(1); hang(r) }))
	defer srv.Close()
	state, _ := testGS(srv).LayerWorks("w", "l", nil)
	if state != wmsUnknown {
		t.Errorf("state=%d, ожидалось wmsUnknown", state)
	}
	if n.Load() != 3 {
		t.Errorf("запросов %d, ожидалось 3 (1 + 2 повтора)", n.Load())
	}
}

func TestLayerWorksStates(t *testing.T) {
	cases := []struct {
		name  string
		serve func(w http.ResponseWriter, calls int32)
		want  int
		calls int32
	}{
		{"503 затем изображение", func(w http.ResponseWriter, c int32) {
			if c == 1 {
				w.WriteHeader(503)
				return
			}
			w.Header().Set("Content-Type", "image/png")
			w.Write([]byte("png"))
		}, wmsWorks, 2},
		{"ServiceException", func(w http.ResponseWriter, c int32) {
			w.Header().Set("Content-Type", "application/vnd.ogc.se_xml")
			w.Write([]byte(`<ServiceException>Rendering process failed</ServiceException>`))
		}, wmsBroken, 1},
		{"401 - не определено, без повторов", func(w http.ResponseWriter, c int32) { w.WriteHeader(401) }, wmsUnknown, 1},
		{"постоянный 503", func(w http.ResponseWriter, c int32) { w.WriteHeader(503) }, wmsUnknown, 3},
	}
	for _, tc := range cases {
		var n atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			tc.serve(w, n.Add(1))
		}))
		state, detail := testGS(srv).LayerWorks("w", "l", nil)
		srv.Close()
		if state != tc.want || n.Load() != tc.calls {
			t.Errorf("%s: state=%d (want %d), запросов %d (want %d), detail=%s", tc.name, state, tc.want, n.Load(), tc.calls, detail)
		}
	}
}

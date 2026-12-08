package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"cleanergs/util"
)

type fakeCatalog struct {
	Catalog
	groups []*GroupData
	global []*GroupData
}

func (f *fakeCatalog) LayerGroups(string) ([]*GroupData, error) { return f.groups, nil }
func (f *fakeCatalog) GlobalLayerGroups() ([]*GroupData, error) { return f.global, nil }

func lay(k string) GroupMember { return GroupMember{Key: k} }
func sub(k string) GroupMember { return GroupMember{Group: true, Key: k} }

// testRun запускает очистку групп в каталоге, где метаданные пишутся во временную папку.
func testRun(t *testing.T, groups []*GroupData, broken ...string) (*run, *[]string) {
	t.Helper()
	dir := t.TempDir()
	old, _ := os.Getwd()
	os.Chdir(dir)
	t.Cleanup(func() { os.Chdir(old) })

	var mu sync.Mutex
	var deleted []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "DELETE" {
			mu.Lock()
			deleted = append(deleted, r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:])
			mu.Unlock()
		}
	}))
	t.Cleanup(srv.Close)
	gs := &GeoServer{base: srv.URL + "/geoserver", hc: &http.Client{Timeout: time.Second}}
	r := newRun(gs, &fakeCatalog{groups: groups}, nil, nil, util.NewLocalMeta(), "ws", false)
	for _, b := range broken {
		r.broken[b] = true
	}
	return r, &deleted
}

func TestCleanGroups(t *testing.T) {
	groups := []*GroupData{
		{Name: "alive", Key: "alive", Members: []GroupMember{lay("ws:a"), lay("ws:b")}},
		{Name: "dead", Key: "dead", Members: []GroupMember{lay("ws:b")}},
		{Name: "empty", Key: "empty"},
		{Name: "parent", Key: "parent", Members: []GroupMember{sub("child")}},
		{Name: "child", Key: "child", Members: []GroupMember{lay("ws:b")}},
		{Name: "mixedParent", Key: "mixedParent", Members: []GroupMember{sub("orphanChild"), lay("ws:a")}},
		{Name: "orphanChild", Key: "orphanChild", Members: []GroupMember{lay("ws:b")}},
		{Name: "external", Key: "external", Members: []GroupMember{sub("ws:elsewhere")}},
	}
	r, deleted := testRun(t, groups, "ws:b")
	r.cleanGroups()

	got := strings.Join(*deleted, ",")
	if got != "dead,empty,parent,child" {
		t.Errorf("удалены группы %q, ожидалось dead,empty,parent,child (родитель раньше вложенной)", got)
	}
	if r.st.groups != 4 || r.st.errors != 0 {
		t.Errorf("stats=%+v", r.st)
	}
	if r.st.unknown != 1 { // orphanChild пуста, но входит в живую группу
		t.Errorf("ожидался 1 пропуск (группа внутри живой группы), stats=%+v", r.st)
	}
	for _, g := range []string{"dead", "empty", "parent", "child"} {
		if _, err := os.Stat(filepath.Join(groupsDir, g+".json")); err != nil {
			t.Errorf("нет файла метаданных группы %s: %v", g, err)
		}
	}
	for _, g := range []string{"alive", "mixedParent", "external", "orphanChild"} {
		if _, err := os.Stat(filepath.Join(groupsDir, g+".json")); err == nil {
			t.Errorf("метаданные группы %s не должны сохраняться", g)
		}
	}
}

func TestCleanGroupsDryRun(t *testing.T) {
	r, deleted := testRun(t, []*GroupData{{Name: "dead", Key: "dead", Members: []GroupMember{lay("ws:b")}}}, "ws:b")
	r.dry = true
	r.cleanGroups()
	if len(*deleted) != 0 || r.st.groups != 1 || !r.gone["dead"] {
		t.Errorf("dry-run: deleted=%v stats=%+v gone=%v", *deleted, r.st, r.gone)
	}
	if _, err := os.Stat(groupsDir); err == nil {
		t.Errorf("в dry-run ничего не должно сохраняться")
	}
}

func TestGroupCycleDoesNotLoop(t *testing.T) {
	groups := []*GroupData{
		{Name: "a", Key: "a", Members: []GroupMember{sub("b")}},
		{Name: "b", Key: "b", Members: []GroupMember{sub("a")}},
	}
	r, deleted := testRun(t, groups)
	r.cleanGroups()
	if len(*deleted) != 0 || r.st.errors != 2 {
		t.Errorf("цикл: deleted=%v stats=%+v", *deleted, r.st)
	}
}

func TestAppendCSV(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "deleted.csv")
	hdr := []string{"id", "workspace", "name", "note"}
	if err := util.AppendCSV(path, hdr, [][]string{{"1", "ws", "a", `x, "y"`}}); err != nil {
		t.Fatal(err)
	}
	if err := util.AppendCSV(path, hdr, [][]string{{"2", "ws", "b", ""}}); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	want := "id,workspace,name,note\n1,ws,a,\"x, \"\"y\"\"\"\n2,ws,b,\n"
	if string(data) != want {
		t.Errorf("CSV:\n%q\nожидалось:\n%q", data, want)
	}
	if err := util.AppendCSV(path, []string{"id", "other"}, [][]string{{"3", "z"}}); err == nil {
		t.Errorf("несовпадение заголовка должно приводить к ошибке")
	}
}

const groupJSON = `{"layerGroup":{"name":"g","mode":"SINGLE","workspace":{"name":"ws"},
 "publishables":{"published":[{"@type":"layer","name":"ws:bad","href":"x"},{"@type":"layer","name":"ws:good","href":"y"}]},
 "styles":{"style":[{"name":"s1"},{"name":"s2"}]},"bounds":{"minx":-180}}}`

func groupServer(t *testing.T, putBody *[]byte) *run {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case "GET":
			w.Write([]byte(groupJSON))
		case "PUT":
			*putBody, _ = io.ReadAll(r.Body)
		}
	}))
	t.Cleanup(srv.Close)
	gs := &GeoServer{base: srv.URL + "/geoserver", hc: &http.Client{Timeout: time.Second}}
	return &run{gs: gs, ws: "ws", broken: map[string]bool{}, gone: map[string]bool{}}
}

func TestRemoveFromLayerGroup(t *testing.T) {
	var put []byte
	r := groupServer(t, &put)
	if err := r.gs.RemoveFromLayerGroup("workspaces/ws/layergroups/g", "ws:bad"); err != nil {
		t.Fatal(err)
	}
	var doc struct {
		LayerGroup struct {
			Publishables struct {
				Published []map[string]any `json:"published"`
			} `json:"publishables"`
			Styles struct {
				Style []map[string]any `json:"style"`
			} `json:"styles"`
			Bounds map[string]any `json:"bounds"`
		} `json:"layerGroup"`
	}
	if err := json.Unmarshal(put, &doc); err != nil {
		t.Fatalf("PUT: %s: %v", put, err)
	}
	pub := doc.LayerGroup.Publishables.Published
	if len(pub) != 1 || pub[0]["name"] != "ws:good" {
		t.Errorf("после удаления остался %v", pub)
	}
	if st := doc.LayerGroup.Styles.Style; len(st) != 1 || st[0]["name"] != "s2" {
		t.Errorf("стили должны остаться в соответствии с публикациями: %v", st)
	}
	if doc.LayerGroup.Bounds["minx"] != float64(-180) {
		t.Errorf("прочие поля группы должны сохраниться: %s", put)
	}
}

func TestRemoveFromLayerGroupAbsentAndLast(t *testing.T) {
	var put []byte
	r := groupServer(t, &put)
	if err := r.gs.RemoveFromLayerGroup("workspaces/ws/layergroups/g", "ws:other"); err != nil || put != nil {
		t.Errorf("слоя нет в группе: err=%v put=%s", err, put)
	}
}

func TestDetachFromGroups(t *testing.T) {
	var put []byte
	r := groupServer(t, &put)
	ld := &LayerData{Name: "bad", Key: "ws:bad"}
	shared := &GroupData{Name: "g", Key: "ws:g", Path: "workspaces/ws/layergroups/g", Doc: json.RawMessage(groupJSON),
		Members: []GroupMember{lay("ws:bad"), lay("ws:good")}}
	alone := &GroupData{Name: "solo", Key: "ws:solo", Path: "workspaces/ws/layergroups/solo", Members: []GroupMember{lay("ws:bad")}}
	r.cat = &fakeCatalog{groups: []*GroupData{shared, alone}}

	removed, deferred, ok := r.detachFromGroups(ld)
	if !ok || !deferred || len(removed) != 1 || removed[0].Name != "g" || put == nil {
		t.Errorf("removed=%v deferred=%v ok=%v put=%v", removed, deferred, ok, put != nil)
	}

	// единственный слой глобальной группы удалить автоматически нельзя
	r.cat = &fakeCatalog{global: []*GroupData{{Name: "all", Global: true, Path: "layergroups/all", Members: []GroupMember{lay("ws:bad")}}}}
	if _, _, ok := r.detachFromGroups(ld); ok || r.st.errors != 1 {
		t.Errorf("глобальная группа с одним слоем: ok=%v errors=%d", ok, r.st.errors)
	}

	// метаданные слоя содержат прежнее состояние группы
	doc, err := layerDocWithGroups(map[string]string{"layer": "x"}, removed)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(doc)
	if !strings.Contains(string(b), "removedFromLayerGroups") || !strings.Contains(string(b), `"name":"g"`) || !strings.Contains(string(b), "ws:good") {
		t.Errorf("метаданные слоя: %s", b)
	}
}

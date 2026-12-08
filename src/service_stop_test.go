package main

import (
	"errors"
	"net/http"
	"testing"
	"time"

	"cleanergs/util"
)

type countCatalog struct {
	Catalog
	names []string
	loads int
}

func (c *countCatalog) LayerNames(string) ([]string, error) { return c.names, nil }
func (c *countCatalog) Load(string, string) (*LayerData, error) {
	c.loads++
	return nil, errors.New("тест")
}
func (c *countCatalog) LayerGroups(string) ([]*GroupData, error)               { return nil, nil }
func (c *countCatalog) GlobalLayerGroups() ([]*GroupData, error)               { return nil, nil }
func (c *countCatalog) OrphanResources(string, []string) ([]*LayerData, error) { return nil, nil }
func (c *countCatalog) EmptyStores(string) ([]*LayerData, error)               { return nil, nil }

func TestCleanWorkspaceStopsOnRequest(t *testing.T) {
	gs := &GeoServer{base: "http://127.0.0.1:1", hc: &http.Client{Timeout: time.Second}}
	pg := NewPG(map[string]string{"PGHOSTADDR": "127.0.0.1", "PGPORT": "1", "PGDATABASE": "x"}, nil)

	cat := &countCatalog{names: []string{"a", "b", "c"}}
	util.ResetStop()
	cleanWorkspace(gs, cat, nil, pg, util.NewLocalMeta(), "ws", true)
	if cat.loads != 3 {
		t.Fatalf("без остановки должны обрабатываться все слои, обработано %d", cat.loads)
	}

	cat = &countCatalog{names: []string{"a", "b", "c"}}
	util.RequestStop("тест")
	defer util.ResetStop()
	cleanWorkspace(gs, cat, nil, pg, util.NewLocalMeta(), "ws", true)
	if cat.loads != 0 {
		t.Errorf("после запроса остановки слои обрабатываться не должны, обработано %d", cat.loads)
	}
}

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

// LayerData - всё, что нужно знать о слое для проверки, сохранения и удаления.
type LayerData struct {
	Name                string
	Key                 string // идентификатор слоя в группах слоёв: REST - "ws:имя", JDBCConfig - id слоя
	Source              SourceInfo
	BBox                *[4]float64 // latLonBoundingBox: minx, miny, maxx, maxy
	StoreSeg, StoreName string
	ResSeg, ResName     string
	LayerDoc, StoreDoc  any // содержимое файлов метаданных
	storeID             string
}

// GroupMember - участник группы слоёв: слой или вложенная группа (Key - как у LayerData.Key).
type GroupMember struct {
	Group bool
	Key   string
}

// GroupData - группа слоёв рабочей области.
type GroupData struct {
	Name    string
	Key     string // идентификатор группы при ссылках из других групп
	Path    string // REST-путь группы (для изменения и удаления)
	Global  bool   // глобальная группа (вне рабочей области)
	Doc     any    // содержимое файла метаданных
	Members []GroupMember
}

// Catalog - источник сведений о каталоге GeoServer (удаление всегда идёт через REST).
type Catalog interface {
	Describe() string
	LayerNames(ws string) ([]string, error)
	Load(ws, name string) (*LayerData, error)
	// StoreHasResources сообщает, остались ли в хранилище слои/ресурсы.
	StoreHasResources(ws string, ld *LayerData) (bool, error)
	// OrphanResources возвращает ресурсы (featuretype, coverage, ...) без слоя, например
	// оставшиеся после прерванного удаления. layers - имена слоёв рабочей области.
	OrphanResources(ws string, layers []string) ([]*LayerData, error)
	// EmptyStores возвращает хранилища без единого ресурса (заполнены только поля хранилища).
	EmptyStores(ws string) ([]*LayerData, error)
	// LayerGroups возвращает группы слоёв рабочей области.
	LayerGroups(ws string) ([]*GroupData, error)
	// GlobalLayerGroups возвращает глобальные группы слоёв (они могут включать слои любой области).
	GlobalLayerGroups() ([]*GroupData, error)
}

// kinds: класс ресурса -> (сегмент пути хранилища, сегмент пути ресурса)
var kinds = map[string][2]string{
	"featureType": {"datastores", "featuretypes"},
	"coverage":    {"coveragestores", "coverages"},
	"wmsLayer":    {"wmsstores", "wmslayers"},
	"wmtsLayer":   {"wmtsstores", "wmtslayers"},
}

var storeRoot = map[string]string{
	"datastores": "dataStore", "coveragestores": "coverageStore",
	"wmsstores": "wmsStore", "wmtsstores": "wmtsStore",
}

var resourceHrefRe = regexp.MustCompile(`/workspaces/[^/]+/([^/]+)/([^/]+)/([^/]+)/([^/]+?)(?:\.json)?$`)

// RestCatalog читает каталог через REST API GeoServer.
type RestCatalog struct{ gs *GeoServer }

func (c *RestCatalog) Describe() string { return "REST API GeoServer" }

func (c *RestCatalog) LayerNames(ws string) ([]string, error) {
	doc, err := c.gs.Get(fmt.Sprintf("workspaces/%s/layers", esc(ws)))
	if err != nil {
		return nil, err
	}
	if doc == nil {
		return nil, fmt.Errorf("рабочая область '%s' не найдена", ws)
	}
	var names []string
	for _, e := range asList(asMap(doc.V["layers"])["layer"]) {
		href, _ := asMap(e)["href"].(string)
		last := href[strings.LastIndex(href, "/")+1:]
		n, err := url.QueryUnescape(strings.TrimSuffix(last, ".json"))
		if err != nil {
			n = strings.TrimSuffix(last, ".json")
		}
		names = append(names, n)
	}
	return names, nil
}

func (c *RestCatalog) Load(ws, name string) (*LayerData, error) {
	layer, err := c.gs.Get(fmt.Sprintf("workspaces/%s/layers/%s", esc(ws), esc(name)))
	if err != nil {
		return nil, err
	}
	if layer == nil {
		return nil, errors.New("слой не найден")
	}
	resource := asMap(layer.inner()["resource"])
	cls, _ := resource["@class"].(string)
	href, _ := resource["href"].(string)
	seg, ok := parseResourceHref(href)
	if _, known := kinds[cls]; !known || !ok {
		return nil, fmt.Errorf("неизвестный ресурс слоя: %v", resource)
	}
	return c.loadResource(ws, name, seg, layer)
}

// parseResourceHref разбирает href ресурса: [сегмент хранилища, хранилище, сегмент ресурса, ресурс].
func parseResourceHref(href string) (seg [4]string, ok bool) {
	m := resourceHrefRe.FindStringSubmatch(href)
	if m == nil {
		return seg, false
	}
	for i := range seg {
		v, err := url.QueryUnescape(m[i+1])
		if err != nil {
			return seg, false
		}
		seg[i] = v
	}
	return seg, true
}

// loadResource собирает данные по ресурсу; layer == nil для ресурса без слоя.
func (c *RestCatalog) loadResource(ws, name string, seg [4]string, layer *Doc) (*LayerData, error) {
	gs := c.gs
	ld := &LayerData{Name: name, Key: ws + ":" + name, StoreSeg: seg[0], StoreName: seg[1], ResSeg: seg[2], ResName: seg[3]}
	storePath := fmt.Sprintf("workspaces/%s/%s/%s", esc(ws), ld.StoreSeg, esc(ld.StoreName))
	res, err := gs.Get(fmt.Sprintf("%s/%s/%s", storePath, ld.ResSeg, esc(ld.ResName)))
	if err != nil {
		return nil, err
	}
	if res == nil {
		return nil, fmt.Errorf("ресурс %s не найден", ld.ResName)
	}
	store, err := gs.Get(storePath)
	if err != nil {
		return nil, err
	}
	if store == nil {
		return nil, fmt.Errorf("хранилище %s не найдено", ld.StoreName)
	}

	if layer != nil {
		ld.LayerDoc = struct {
			Layer    json.RawMessage `json:"layer"`
			Resource json.RawMessage `json:"resource"`
		}{layer.Raw, res.Raw}
	} else {
		ld.LayerDoc = struct {
			Resource json.RawMessage `json:"resource"`
		}{res.Raw}
	}
	ld.StoreDoc = json.RawMessage(store.Raw)

	r := res.inner()
	fillRestStore(&ld.Source, asMap(store.V[storeRoot[ld.StoreSeg]]))
	si := &ld.Source
	si.ResName, _ = r["name"].(string)
	si.NativeName, _ = r["nativeName"].(string)
	si.VirtualSQL, si.HasVirtual = virtualTableSQL(r)
	if bb := asMap(r["latLonBoundingBox"]); bb != nil {
		a, b, c2, d := num(bb["minx"]), num(bb["miny"]), num(bb["maxx"]), num(bb["maxy"])
		if a != nil && b != nil && c2 != nil && d != nil {
			ld.BBox = &[4]float64{*a, *b, *c2, *d}
		}
	}
	return ld, nil
}

func fillRestStore(si *SourceInfo, st map[string]any) {
	si.StoreType, _ = st["type"].(string)
	si.URL, _ = st["url"].(string)
	si.Params = connParams(st)
}

func hrefName(href string) string {
	last := href[strings.LastIndex(href, "/")+1:]
	last = strings.TrimSuffix(last, ".json")
	if n, err := url.QueryUnescape(last); err == nil {
		return n
	}
	return last
}

func (c *RestCatalog) OrphanResources(ws string, layers []string) ([]*LayerData, error) {
	have := map[string]bool{}
	for _, l := range layers {
		have[l] = true
	}
	var out []*LayerData
	for _, cls := range []string{"featureType", "coverage", "wmsLayer", "wmtsLayer"} {
		resSeg := kinds[cls][1]
		doc, err := c.gs.Get(fmt.Sprintf("workspaces/%s/%s", esc(ws), resSeg))
		if err != nil {
			return nil, err
		}
		if doc == nil {
			continue
		}
		for _, v := range doc.V {
			for _, e := range asList(asMap(v)[cls]) {
				// в списках рабочей области href не содержит хранилища - берём его из самого ресурса
				href, _ := asMap(e)["href"].(string)
				name := hrefName(href)
				if have[name] {
					continue
				}
				res, err := c.gs.Get(fmt.Sprintf("workspaces/%s/%s/%s", esc(ws), resSeg, esc(name)))
				if err != nil {
					return nil, err
				}
				if res == nil {
					continue
				}
				storeHref, _ := asMap(res.inner()["store"])["href"].(string)
				if storeHref == "" {
					return nil, fmt.Errorf("у ресурса %s нет ссылки на хранилище", name)
				}
				ld, err := c.loadResource(ws, name, [4]string{kinds[cls][0], hrefName(storeHref), resSeg, name}, nil)
				if err != nil {
					return nil, err
				}
				out = append(out, ld)
			}
		}
	}
	return out, nil
}

func (c *RestCatalog) EmptyStores(ws string) ([]*LayerData, error) {
	resSegOf := map[string]string{}
	for _, k := range kinds {
		resSegOf[k[0]] = k[1]
	}
	var out []*LayerData
	for storeSeg, root := range storeRoot {
		list, err := c.gs.Get(fmt.Sprintf("workspaces/%s/%s", esc(ws), storeSeg))
		if err != nil {
			return nil, err
		}
		if list == nil {
			continue
		}
		for _, v := range list.V {
			for _, e := range asList(asMap(v)[root]) {
				href, _ := asMap(e)["href"].(string)
				name := hrefName(href)
				ld := &LayerData{StoreSeg: storeSeg, StoreName: name, ResSeg: resSegOf[storeSeg]}
				has, err := c.StoreHasResources(ws, ld)
				if err != nil {
					return nil, err
				}
				if has {
					continue
				}
				store, err := c.gs.Get(fmt.Sprintf("workspaces/%s/%s/%s", esc(ws), storeSeg, esc(name)))
				if err != nil {
					return nil, err
				}
				if store == nil {
					continue
				}
				ld.Name = name
				ld.StoreDoc = json.RawMessage(store.Raw)
				ld.Source.StoreOnly = true
				fillRestStore(&ld.Source, asMap(store.V[root]))
				out = append(out, ld)
			}
		}
	}
	return out, nil
}

func (c *RestCatalog) StoreHasResources(ws string, ld *LayerData) (bool, error) {
	left, err := c.gs.Get(fmt.Sprintf("workspaces/%s/%s/%s/%s", esc(ws), ld.StoreSeg, esc(ld.StoreName), ld.ResSeg))
	if err != nil || left == nil {
		return false, err
	}
	for _, v := range left.V {
		if len(asMap(v)) > 0 {
			return true, nil
		}
	}
	return false, nil
}

func virtualTableSQL(res map[string]any) (string, bool) {
	for _, e := range asList(asMap(res["metadata"])["entry"]) {
		em := asMap(e)
		if em["@key"] != "JDBC_VIRTUAL_TABLE" {
			continue
		}
		vt := asMap(em["virtualTable"])
		sql, _ := vt["sql"].(string)
		for _, p := range asList(vt["parameter"]) {
			pm := asMap(p)
			def := ""
			if pm["defaultValue"] != nil {
				def = fmt.Sprint(pm["defaultValue"])
			}
			sql = strings.ReplaceAll(sql, "%"+fmt.Sprint(pm["name"])+"%", def)
		}
		return substVirtualSQL(sql), true
	}
	return "", false
}

func substVirtualSQL(sql string) string {
	return strings.TrimRight(strings.TrimSpace(sql), "; \t\r\n")
}

func connParams(store map[string]any) map[string]string {
	out := map[string]string{}
	for _, e := range asList(asMap(store["connectionParameters"])["entry"]) {
		em := asMap(e)
		if k, ok := em["@key"].(string); ok && em["$"] != nil {
			out[k] = fmt.Sprint(em["$"])
		}
	}
	return out
}

func (c *RestCatalog) LayerGroups(ws string) ([]*GroupData, error) {
	return c.listGroups(fmt.Sprintf("workspaces/%s/layergroups", esc(ws)), ws)
}

func (c *RestCatalog) GlobalLayerGroups() ([]*GroupData, error) {
	return c.listGroups("layergroups", "")
}

// listGroups читает группы по REST-пути списка; ws пуст для глобальных групп.
func (c *RestCatalog) listGroups(listPath, ws string) ([]*GroupData, error) {
	list, err := c.gs.Get(listPath)
	if err != nil {
		return nil, err
	}
	if list == nil {
		return nil, nil
	}
	var out []*GroupData
	for _, v := range list.V {
		for _, e := range asList(asMap(v)["layerGroup"]) {
			href, _ := asMap(e)["href"].(string)
			name := hrefName(href)
			path := listPath + "/" + esc(name)
			doc, err := c.gs.Get(path)
			if err != nil {
				return nil, err
			}
			if doc == nil {
				continue
			}
			key := name
			if ws != "" {
				key = ws + ":" + name
			}
			g := &GroupData{Name: name, Key: key, Path: path, Global: ws == "", Doc: json.RawMessage(doc.Raw)}
			for _, pv := range asList(asMap(doc.inner()["publishables"])["published"]) {
				pm := asMap(pv)
				mk, _ := pm["name"].(string)
				if mk == "" {
					mk = hrefName(fmt.Sprint(pm["href"]))
				}
				g.Members = append(g.Members, GroupMember{Group: pm["@type"] == "layerGroup", Key: mk})
			}
			out = append(out, g)
		}
	}
	return out, nil
}

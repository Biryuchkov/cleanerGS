package main

import (
	"encoding/json"
	"fmt"

	"cleanergs/util"
)

const (
	layersDir      = "./deleted-layers"
	storesDir      = "./deleted-data-sources"
	groupsDir      = "./deleted-layers-group"
	mapLayerDir    = "./deleted-map-layer"
	mapLayerSchema = "map"
	mapLayerTable  = "layer"
)

type stats struct{ removed, stores, groups, mapRows, kept, unknown, errors int }

func (s *stats) add(o stats) {
	s.removed += o.removed
	s.stores += o.stores
	s.groups += o.groups
	s.mapRows += o.mapRows
	s.kept += o.kept
	s.unknown += o.unknown
	s.errors += o.errors
}

func (s stats) String() string {
	return fmt.Sprintf("удалено слоёв %d, хранилищ %d, групп слоёв %d, строк map.layer %d, оставлено %d, не проверено %d, ошибок %d",
		s.removed, s.stores, s.groups, s.mapRows, s.kept, s.unknown, s.errors)
}

// run - состояние одного запуска очистки рабочей области.
type run struct {
	gs      *GeoServer
	cat     Catalog
	checker *SourceChecker
	pg      *PG
	meta    util.MetaStore // куда сохраняются метаданные удаляемых объектов
	ws      string
	dry     bool
	st      stats

	// broken - ключи слоёв (LayerData.Key), признанных неработающими: удалённых, подлежащих
	// удалению (dry-run) или отложенных из-за групп слоёв. Нужны для проверки групп.
	broken map[string]bool
	// gone - имена слоёв и групп, которые в режиме dry-run были бы удалены (для проверки map.layer).
	gone map[string]bool
	// pending - неработающие слои, которые GeoServer не дал удалить, потому что они входят в группы слоёв.
	pending []*pendingLayer
}

// pendingLayer - неработающий слой, который единственный в какой-то группе слоёв: он удаляется после
// очистки групп. removed - группы, из которых слой уже убран.
type pendingLayer struct {
	ld      *LayerData
	removed []removedGroup
}

// removedGroup - группа, из которой убран слой; в метаданные слоя записывается прежнее состояние группы.
type removedGroup struct {
	Name   string `json:"name"`
	Global bool   `json:"global"`
	Doc    any    `json:"layerGroup"`
}

// layerDocWithGroups добавляет в метаданные слоя список групп, из которых он был убран.
func layerDocWithGroups(doc any, removed []removedGroup) (any, error) {
	if len(removed) == 0 {
		return doc, nil
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		return nil, err
	}
	m := map[string]json.RawMessage{}
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	extra, err := json.Marshal(removed)
	if err != nil {
		return nil, err
	}
	m["removedFromLayerGroups"] = extra
	return m, nil
}

// groupsContaining возвращает группы слоёв (рабочей области и глобальные), в которые входит слой.
func (r *run) groupsContaining(ld *LayerData) ([]*GroupData, error) {
	local, err := r.cat.LayerGroups(r.ws)
	if err != nil {
		return nil, err
	}
	global, err := r.cat.GlobalLayerGroups()
	if err != nil {
		return nil, err
	}
	var out []*GroupData
	for _, g := range append(local, global...) {
		for _, m := range g.Members {
			if !m.Group && m.Key == ld.Key {
				out = append(out, g)
				break
			}
		}
	}
	return out, nil
}

// othersIn - число участников группы, кроме слоя ld.
func othersIn(g *GroupData, ld *LayerData) int {
	n := 0
	for _, m := range g.Members {
		if m.Group || m.Key != ld.Key {
			n++
		}
	}
	return n
}

func newRun(gs *GeoServer, cat Catalog, checker *SourceChecker, pg *PG, meta util.MetaStore, ws string, dry bool) *run {
	return &run{gs: gs, cat: cat, checker: checker, pg: pg, meta: meta, ws: ws, dry: dry, broken: map[string]bool{}, gone: map[string]bool{}}
}

// save сохраняет метаданные удаляемого объекта (локально или в S3 по META_STORE).
func (r *run) save(kind, name string, doc any, secret bool) (string, error) {
	return r.meta.SaveJSON(kind, r.ws, name, doc, secret)
}

func storePath(ws string, ld *LayerData) string {
	return fmt.Sprintf("workspaces/%s/%s/%s", esc(ws), ld.StoreSeg, esc(ld.StoreName))
}

func resourcePath(ws string, ld *LayerData) string {
	return fmt.Sprintf("%s/%s/%s", storePath(ws, ld), ld.ResSeg, esc(ld.ResName))
}

func layerPath(ws, name string) string {
	return fmt.Sprintf("workspaces/%s/layers/%s", esc(ws), esc(name))
}

func (r *run) processLayer(name string) {
	ld, err := r.cat.Load(r.ws, name)
	var status, detail string
	if err == nil {
		status, detail, err = r.checker.Check(&ld.Source)
	}
	if err != nil {
		logf("[ОШИБКА] %s: %v", name, err)
		r.st.errors++
		return
	}

	switch status {
	case statusOK:
		logf("[OK] %s: источник доступен (%s)", name, detail)
		r.st.kept++
		return
	case statusUnknown:
		logf("[ПРОПУСК] %s: источник не проверен - %s", name, detail)
		r.st.unknown++
		return
	}

	state, werr := r.gs.LayerWorks(r.ws, name, ld.BBox)
	switch state {
	case wmsWorks:
		logf("[ОСТАВЛЕН] %s: %s, но слой работает", name, detail)
		r.st.kept++
		return
	case wmsUnknown:
		logf("[ОШИБКА] %s: %s, но работоспособность слоя определить не удалось (%s); слой не удалён", name, detail, werr)
		r.st.errors++
		return
	}
	logf("[УДАЛЕНИЕ] %s: %s; слой не работает (%s)", name, detail, werr)
	r.broken[ld.Key] = true

	if r.dry {
		r.gone[name] = true
		if groups, err := r.groupsContaining(ld); err == nil {
			for _, g := range groups {
				switch {
				case othersIn(g, ld) > 0:
					logf("    (dry-run) убрать слой из группы слоёв %s", g.Name)
				case g.Global:
					logf("    (dry-run) слой единственный в глобальной группе %s: автоматически удалить нельзя", g.Name)
				default:
					logf("    (dry-run) слой единственный в группе %s: слой будет удалён после удаления группы", g.Name)
				}
			}
		}
		logf("    (dry-run) сохранить слой в %s, удалить слой и ресурс", layersDir)
		logf("    (dry-run) сохранить хранилище '%s' в %s и удалить, если в нём не останется слоёв", ld.StoreName, storesDir)
		return
	}

	// слой, входящий в группы слоёв, сначала убираем из групп (GeoServer не удаляет слои из групп)
	removed, deferred, ok := r.detachFromGroups(ld)
	if !ok {
		return
	}
	if deferred {
		logf("[ОТЛОЖЕНО] %s: слой единственный в группе слоёв; он будет удалён после удаления группы", name)
		r.pending = append(r.pending, &pendingLayer{ld, removed})
		return
	}
	r.deleteLayer(ld, removed)
}

// detachFromGroups убирает слой из всех групп, где есть другие участники. deferred - слой остался
// единственным в какой-то группе рабочей области (её удалит cleanGroups); ok=false - ошибка
// (она уже записана), слой удалять нельзя.
func (r *run) detachFromGroups(ld *LayerData) (removed []removedGroup, deferred, ok bool) {
	groups, err := r.groupsContaining(ld)
	if err != nil {
		logf("[ОШИБКА] %s: не удалось получить группы слоёв: %v; слой не удалён", ld.Name, err)
		r.st.errors++
		return nil, false, false
	}
	member := r.ws + ":" + ld.Name
	for _, g := range groups {
		if othersIn(g, ld) == 0 {
			if g.Global {
				logf("[ОШИБКА] %s: слой единственный в глобальной группе слоёв %s; удалить его автоматически нельзя", ld.Name, g.Name)
				r.st.errors++
				return nil, false, false
			}
			deferred = true
			continue
		}
		if err := r.gs.RemoveFromLayerGroup(g.Path, member); err != nil {
			logf("[ОШИБКА] %s: не удалось убрать слой из группы слоёв %s: %v; слой не удалён", ld.Name, g.Name, err)
			r.st.errors++
			return nil, false, false
		}
		logf("    слой убран из группы слоёв %s", g.Name)
		removed = append(removed, removedGroup{Name: g.Name, Global: g.Global, Doc: g.Doc})
	}
	return removed, deferred, true
}

// deleteLayer сохраняет метаданные слоя и удаляет слой, затем ресурс и опустевшее хранилище.
func (r *run) deleteLayer(ld *LayerData, removed []removedGroup) {
	doc, err := layerDocWithGroups(ld.LayerDoc, removed)
	if err == nil {
		var p string
		if p, err = r.save(layersDir, ld.Name, doc, false); err == nil {
			logf("    метаданные слоя: %s", p)
			err = r.gs.Delete(layerPath(r.ws, ld.Name), false)
		}
	}
	if err != nil {
		logf("[ОШИБКА] %s: %v", ld.Name, err)
		r.st.errors++
		return
	}
	r.finishLayer(ld)
}

// finishLayer удаляет ресурс уже удалённого слоя и, если нужно, опустевшее хранилище.
func (r *run) finishLayer(ld *LayerData) {
	if err := r.gs.Delete(resourcePath(r.ws, ld), true); err != nil {
		logf("[ОШИБКА] %s: %v", ld.Name, err)
		r.st.errors++
		return
	}
	logf("    слой %s удалён", ld.Name)
	r.st.removed++
	r.removeStoreIfEmpty(ld)
}

// retryPending удаляет слои, отложенные до очистки групп.
func (r *run) retryPending() {
	for _, p := range r.pending {
		groups, err := r.groupsContaining(p.ld)
		if err != nil {
			logf("[ОШИБКА] %s: не удалось получить группы слоёв: %v; слой не удалён", p.ld.Name, err)
			r.st.errors++
			continue
		}
		if len(groups) > 0 {
			logf("[ОШИБКА] %s: слой не работает, но остаётся в группе слоёв %s (она не удалена); удалите слой из группы вручную", p.ld.Name, groups[0].Name)
			r.st.errors++
			continue
		}
		r.deleteLayer(p.ld, p.removed)
	}
	r.pending = nil
}

// removeStoreIfEmpty сохраняет метаданные хранилища и удаляет его, если в нём не осталось ресурсов.
func (r *run) removeStoreIfEmpty(ld *LayerData) {
	left, err := r.cat.StoreHasResources(r.ws, ld)
	if err == nil && left {
		logf("    хранилище '%s' оставлено: в нём есть другие слои", ld.StoreName)
		return
	}
	if err == nil {
		var p string
		if p, err = r.save(storesDir, ld.StoreName, ld.StoreDoc, true); err == nil {
			logf("    метаданные хранилища: %s", p)
			if err = r.gs.Delete(storePath(r.ws, ld), false); err == nil {
				logf("    хранилище '%s' удалено", ld.StoreName)
				r.st.stores++
			}
		}
	}
	if err != nil {
		logf("[ОШИБКА] хранилище '%s': %v", ld.StoreName, err)
		r.st.errors++
	}
}

// cleanOrphans доводит до конца прерванную очистку (например, после таймаута):
// удаляет ресурсы без слоя и пустые хранилища, если их источник утрачен.
func (r *run) cleanOrphans(layers []string) {
	resources, err := r.cat.OrphanResources(r.ws, layers)
	if err != nil {
		logf("[ОШИБКА] поиск ресурсов без слоя: %v", err)
		r.st.errors++
		return
	}
	for _, ld := range resources {
		status, detail, err := r.checker.Check(&ld.Source)
		switch {
		case err != nil:
			logf("[ОШИБКА] ресурс без слоя %s: %v", ld.ResName, err)
			r.st.errors++
			continue
		case status != statusMissing:
			logf("[ПРОПУСК] ресурс без слоя %s: источник не утрачен или не проверен (%s)", ld.ResName, detail)
			r.st.unknown++
			continue
		}
		logf("[УДАЛЕНИЕ] ресурс без слоя %s: %s", ld.ResName, detail)
		if r.dry {
			logf("    (dry-run) сохранить в %s, удалить ресурс; затем хранилище, если оно опустеет", layersDir)
			continue
		}
		p, err := r.save(layersDir, ld.ResName, ld.LayerDoc, false)
		if err == nil {
			logf("    метаданные ресурса: %s", p)
			err = r.gs.Delete(resourcePath(r.ws, ld), true)
		}
		if err != nil {
			logf("[ОШИБКА] ресурс %s: %v", ld.ResName, err)
			r.st.errors++
			continue
		}
		logf("    ресурс удалён")
		r.st.removed++
		r.removeStoreIfEmpty(ld)
	}

	stores, err := r.cat.EmptyStores(r.ws)
	if err != nil {
		logf("[ОШИБКА] поиск пустых хранилищ: %v", err)
		r.st.errors++
		return
	}
	for _, ld := range stores {
		status, detail, err := r.checker.Check(&ld.Source)
		switch {
		case err != nil:
			logf("[ОШИБКА] пустое хранилище '%s': %v", ld.StoreName, err)
			r.st.errors++
			continue
		case status != statusMissing:
			logf("[ПРОПУСК] пустое хранилище '%s': источник не утрачен или не проверен (%s)", ld.StoreName, detail)
			r.st.unknown++
			continue
		}
		logf("[УДАЛЕНИЕ] пустое хранилище '%s': %s", ld.StoreName, detail)
		if r.dry {
			logf("    (dry-run) сохранить хранилище в %s и удалить", storesDir)
			continue
		}
		p, err := r.save(storesDir, ld.StoreName, ld.StoreDoc, true)
		if err == nil {
			logf("    метаданные хранилища: %s", p)
			err = r.gs.Delete(storePath(r.ws, ld), false)
		}
		if err != nil {
			logf("[ОШИБКА] хранилище '%s': %v", ld.StoreName, err)
			r.st.errors++
			continue
		}
		logf("    хранилище удалено")
		r.st.stores++
	}
}

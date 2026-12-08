package main

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

type jdbcObject struct {
	ID  string `json:"id"`
	XML string `json:"xml"`
}

// JDBCCatalog читает каталог GeoServer из таблиц модуля JDBCConfig (схема GSSCHEMA).
// Только чтение: удаление объектов выполняется через REST API, чтобы GeoServer
// обновил свои кэши.
type JDBCCatalog struct {
	pg     *PG
	schema string
	layers map[string]string // имя слоя -> XML (заполняется в LayerNames)
}

func NewJDBCCatalog(pg *PG, schema string) *JDBCCatalog {
	return &JDBCCatalog{pg: pg, schema: schema, layers: map[string]string{}}
}

func (c *JDBCCatalog) Describe() string {
	return fmt.Sprintf("таблицы JDBCConfig, БД %s, схема %s", c.pg.Database(), c.schema)
}

func (c *JDBCCatalog) q(table string) string {
	return pgx.Identifier{c.schema, table}.Sanitize()
}

func ctx60() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), 60*time.Second)
}

// Verify проверяет, что в схеме есть таблицы JDBCConfig.
func (c *JDBCCatalog) Verify() error {
	ctx, cancel := ctx60()
	defer cancel()
	conn, err := c.pg.Conn(ctx)
	if err != nil {
		return err
	}
	for _, t := range []string{"object", "object_property", "type", "property_type"} {
		var ok bool
		if err := conn.QueryRow(ctx, "SELECT to_regclass($1) IS NOT NULL", c.q(t)).Scan(&ok); err != nil {
			return fmt.Errorf("ошибка запроса к PostgreSQL: %w", err)
		}
		if !ok {
			return fmt.Errorf("в схеме '%s' БД '%s' нет таблицы JDBCConfig '%s' (проверьте GSSCHEMA и GSDATABASE)", c.schema, c.pg.Database(), t)
		}
	}
	return nil
}

// byProperty возвращает условие «у объекта есть свойство name со значением $n».
func (c *JDBCCatalog) byProperty(name string, arg int) string {
	return fmt.Sprintf(`o.oid IN (SELECT op.oid FROM %s op JOIN %s pt ON pt.oid = op.property_type
		WHERE pt.name = '%s' AND op.value = $%d)`, c.q("object_property"), c.q("property_type"), name, arg)
}

func (c *JDBCCatalog) LayerNames(ws string) ([]string, error) {
	ctx, cancel := ctx60()
	defer cancel()
	conn, err := c.pg.Conn(ctx)
	if err != nil {
		return nil, err
	}
	var n int
	err = conn.QueryRow(ctx, fmt.Sprintf(`SELECT count(*) FROM %s o JOIN %s t ON t.oid = o.type_id
		WHERE t.typename = 'org.geoserver.catalog.WorkspaceInfo' AND `+c.byProperty("name", 1),
		c.q("object"), c.q("type")), ws).Scan(&n)
	if err != nil {
		return nil, fmt.Errorf("ошибка запроса к каталогу: %w", err)
	}
	if n == 0 {
		return nil, fmt.Errorf("рабочая область '%s' не найдена в каталоге JDBCConfig", ws)
	}

	rows, err := conn.Query(ctx, fmt.Sprintf(`SELECT o.blob FROM %s o JOIN %s t ON t.oid = o.type_id
		WHERE t.typename = 'org.geoserver.catalog.LayerInfo' AND `+c.byProperty("resource.store.workspace.name", 1),
		c.q("object"), c.q("type")), ws)
	if err != nil {
		return nil, fmt.Errorf("ошибка запроса к каталогу: %w", err)
	}
	defer rows.Close()
	c.layers = map[string]string{}
	var names []string
	for rows.Next() {
		var blob string
		if err := rows.Scan(&blob); err != nil {
			return nil, err
		}
		root, err := parseXML(blob)
		if err != nil {
			return nil, err
		}
		name := root.val("name")
		c.layers[name] = blob
		names = append(names, name)
	}
	sort.Strings(names)
	return names, rows.Err()
}

func (c *JDBCCatalog) blob(id string) (string, error) {
	ctx, cancel := ctx60()
	defer cancel()
	conn, err := c.pg.Conn(ctx)
	if err != nil {
		return "", err
	}
	var blob string
	err = conn.QueryRow(ctx, fmt.Sprintf("SELECT blob FROM %s WHERE id = $1", c.q("object")), id).Scan(&blob)
	if err == pgx.ErrNoRows {
		return "", fmt.Errorf("объект %s отсутствует в каталоге", id)
	}
	return blob, err
}

func (c *JDBCCatalog) Load(ws, name string) (*LayerData, error) {
	layerXML, ok := c.layers[name]
	if !ok {
		return nil, fmt.Errorf("слой не найден в каталоге")
	}
	layer, err := parseXML(layerXML)
	if err != nil {
		return nil, err
	}
	resNode := layer.child("resource")
	cls := ""
	if resNode != nil {
		cls = resNode.attrs["class"]
	}
	if _, ok := kinds[cls]; !ok || resNode.val("id") == "" {
		return nil, fmt.Errorf("неизвестный ресурс слоя (class=%q)", cls)
	}
	resID := resNode.val("id")
	resXML, err := c.blob(resID)
	if err != nil {
		return nil, err
	}
	ld, err := c.fromResource(name, resID, resXML)
	if err != nil {
		return nil, err
	}
	ld.Key = layer.val("id")
	ld.LayerDoc = struct {
		Source   string     `json:"source"`
		Schema   string     `json:"schema"`
		Layer    jdbcObject `json:"layer"`
		Resource jdbcObject `json:"resource"`
	}{"jdbcconfig", c.schema, jdbcObject{layer.val("id"), layerXML}, jdbcObject{resID, resXML}}
	return ld, nil
}

// fromResource собирает данные по XML ресурса и его хранилища (слой добавляет вызывающий).
func (c *JDBCCatalog) fromResource(name, resID, resXML string) (*LayerData, error) {
	res, err := parseXML(resXML)
	if err != nil {
		return nil, err
	}
	seg, ok := kinds[res.name]
	if !ok {
		return nil, fmt.Errorf("неизвестный тип ресурса %q", res.name)
	}
	storeID := res.child("store").val("id")
	if storeID == "" {
		return nil, fmt.Errorf("у ресурса %s нет хранилища", resID)
	}
	storeXML, err := c.blob(storeID)
	if err != nil {
		return nil, err
	}
	store, err := parseXML(storeXML)
	if err != nil {
		return nil, err
	}

	ld := &LayerData{
		Name: name, StoreSeg: seg[0], ResSeg: seg[1],
		StoreName: store.val("name"), ResName: res.val("name"), storeID: storeID,
		LayerDoc: struct {
			Source   string     `json:"source"`
			Schema   string     `json:"schema"`
			Resource jdbcObject `json:"resource"`
		}{"jdbcconfig", c.schema, jdbcObject{resID, resXML}},
		StoreDoc: c.storeDoc(storeID, storeXML),
	}
	fillJDBCStore(&ld.Source, store)
	si := &ld.Source
	si.ResName = res.val("name")
	si.NativeName = res.val("nativeName")
	for _, e := range res.child("metadata").children("entry") {
		if e.attrs["key"] != "JDBC_VIRTUAL_TABLE" {
			continue
		}
		vt := e.child("virtualTable")
		sql := vt.val("sql")
		for _, p := range vt.children("parameter") {
			sql = strings.ReplaceAll(sql, "%"+p.val("name")+"%", p.val("defaultValue"))
		}
		si.VirtualSQL, si.HasVirtual = substVirtualSQL(sql), true
	}
	bb := res.child("latLonBoundingBox")
	var v [4]float64
	good := bb != nil
	for i, k := range []string{"minx", "miny", "maxx", "maxy"} {
		f, err := strconv.ParseFloat(bb.val(k), 64)
		if err != nil {
			good = false
			break
		}
		v[i] = f
	}
	if good {
		ld.BBox = &v
	}
	return ld, nil
}

func (c *JDBCCatalog) storeDoc(id, xml string) any {
	return struct {
		Source string     `json:"source"`
		Schema string     `json:"schema"`
		Store  jdbcObject `json:"store"`
	}{"jdbcconfig", c.schema, jdbcObject{id, xml}}
}

func fillJDBCStore(si *SourceInfo, store *xnode) {
	si.StoreType = store.val("type")
	si.URL = store.val("url")
	si.Params = map[string]string{}
	for _, e := range store.child("connectionParameters").children("entry") {
		si.Params[e.attrs["key"]] = e.val()
		if e.attrs["key"] == "" && len(e.kids) == 2 { // запасной формат <entry><string>k</string><string>v</string></entry>
			si.Params[e.kids[0].val()] = e.kids[1].val()
		}
	}
}

const (
	resourceTypes = `'org.geoserver.catalog.FeatureTypeInfo', 'org.geoserver.catalog.CoverageInfo',
		'org.geoserver.catalog.WMSLayerInfo', 'org.geoserver.catalog.WMTSLayerInfo'`
	storeTypes = `'org.geoserver.catalog.DataStoreInfo', 'org.geoserver.catalog.CoverageStoreInfo',
		'org.geoserver.catalog.WMSStoreInfo', 'org.geoserver.catalog.WMTSStoreInfo'`
)

// storesOfWorkspace - условие «объект o - хранилище рабочей области $1».
func (c *JDBCCatalog) storesOfWorkspace() string {
	return fmt.Sprintf(`t.typename IN (%s) AND `+c.byProperty("workspace.name", 1), storeTypes)
}

func (c *JDBCCatalog) OrphanResources(ws string, _ []string) ([]*LayerData, error) {
	ctx, cancel := ctx60()
	defer cancel()
	conn, err := c.pg.Conn(ctx)
	if err != nil {
		return nil, err
	}
	// ресурсы хранилищ рабочей области, на которые не ссылается ни один слой
	rows, err := conn.Query(ctx, fmt.Sprintf(`SELECT o.id, o.blob FROM %[1]s o JOIN %[2]s t ON t.oid = o.type_id
		WHERE t.typename IN (%[3]s)
		  AND o.oid IN (SELECT rp.oid FROM %[4]s rp JOIN %[5]s rpt ON rpt.oid = rp.property_type
		                WHERE rpt.name = 'store.id' AND rp.value IN (
		                    SELECT o.id FROM %[1]s o JOIN %[2]s t ON t.oid = o.type_id WHERE %[6]s))
		  AND NOT EXISTS (SELECT 1 FROM %[4]s lp JOIN %[5]s lpt ON lpt.oid = lp.property_type
		                  WHERE lpt.name = 'resource.id' AND lp.value = o.id)`,
		c.q("object"), c.q("type"), resourceTypes, c.q("object_property"), c.q("property_type"),
		c.storesOfWorkspace()), ws)
	if err != nil {
		return nil, fmt.Errorf("ошибка запроса к каталогу: %w", err)
	}
	type rec struct{ id, xml string }
	var recs []rec
	for rows.Next() {
		var r rec
		if err := rows.Scan(&r.id, &r.xml); err != nil {
			rows.Close()
			return nil, err
		}
		recs = append(recs, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	var out []*LayerData
	for _, r := range recs {
		root, err := parseXML(r.xml)
		if err != nil {
			return nil, err
		}
		ld, err := c.fromResource(root.val("name"), r.id, r.xml)
		if err != nil {
			return nil, err
		}
		out = append(out, ld)
	}
	return out, nil
}

func (c *JDBCCatalog) EmptyStores(ws string) ([]*LayerData, error) {
	ctx, cancel := ctx60()
	defer cancel()
	conn, err := c.pg.Conn(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := conn.Query(ctx, fmt.Sprintf(`SELECT o.id, o.blob FROM %[1]s o JOIN %[2]s t ON t.oid = o.type_id
		WHERE %[3]s
		  AND NOT EXISTS (SELECT 1 FROM %[4]s sp JOIN %[5]s spt ON spt.oid = sp.property_type
		                  WHERE spt.name = 'store.id' AND sp.value = o.id)`,
		c.q("object"), c.q("type"), c.storesOfWorkspace(), c.q("object_property"), c.q("property_type")), ws)
	if err != nil {
		return nil, fmt.Errorf("ошибка запроса к каталогу: %w", err)
	}
	defer rows.Close()
	segOf := map[string][2]string{}
	for _, k := range kinds {
		segOf[storeRoot[k[0]]] = k
	}
	var out []*LayerData
	for rows.Next() {
		var id, xml string
		if err := rows.Scan(&id, &xml); err != nil {
			return nil, err
		}
		store, err := parseXML(xml)
		if err != nil {
			return nil, err
		}
		seg, ok := segOf[store.name]
		if !ok {
			continue
		}
		ld := &LayerData{
			Name: store.val("name"), StoreSeg: seg[0], ResSeg: seg[1], StoreName: store.val("name"),
			storeID: id, StoreDoc: c.storeDoc(id, xml),
		}
		ld.Source.StoreOnly = true
		fillJDBCStore(&ld.Source, store)
		out = append(out, ld)
	}
	return out, rows.Err()
}

func (c *JDBCCatalog) StoreHasResources(ws string, ld *LayerData) (bool, error) {
	ctx, cancel := ctx60()
	defer cancel()
	conn, err := c.pg.Conn(ctx)
	if err != nil {
		return false, err
	}
	var n int
	err = conn.QueryRow(ctx, fmt.Sprintf(`SELECT count(*) FROM %s o JOIN %s t ON t.oid = o.type_id
		WHERE t.typename IN ('org.geoserver.catalog.FeatureTypeInfo', 'org.geoserver.catalog.CoverageInfo',
		                     'org.geoserver.catalog.WMSLayerInfo', 'org.geoserver.catalog.WMTSLayerInfo')
		AND `+c.byProperty("store.id", 1), c.q("object"), c.q("type")), ld.storeID).Scan(&n)
	if err != nil {
		return false, fmt.Errorf("ошибка запроса к каталогу: %w", err)
	}
	return n > 0, nil
}

func (c *JDBCCatalog) LayerGroups(ws string) ([]*GroupData, error) {
	return c.groups(ws, false)
}

func (c *JDBCCatalog) GlobalLayerGroups() ([]*GroupData, error) {
	return c.groups("", true)
}

// groups читает группы слоёв рабочей области ws или (global) глобальные группы.
func (c *JDBCCatalog) groups(ws string, global bool) ([]*GroupData, error) {
	ctx, cancel := ctx60()
	defer cancel()
	conn, err := c.pg.Conn(ctx)
	if err != nil {
		return nil, err
	}
	query := fmt.Sprintf(`SELECT o.id, o.blob FROM %s o JOIN %s t ON t.oid = o.type_id
		WHERE t.typename = 'org.geoserver.catalog.LayerGroupInfo'`, c.q("object"), c.q("type"))
	var args []any
	if !global {
		query += " AND " + c.byProperty("workspace.name", 1)
		args = append(args, ws)
	}
	rows, err := conn.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("ошибка запроса к каталогу: %w", err)
	}
	defer rows.Close()
	var out []*GroupData
	for rows.Next() {
		var id, xml string
		if err := rows.Scan(&id, &xml); err != nil {
			return nil, err
		}
		root, err := parseXML(xml)
		if err != nil {
			return nil, err
		}
		if global && root.child("workspace") != nil {
			continue
		}
		name := root.val("name")
		path := "layergroups/" + esc(name)
		if !global {
			path = fmt.Sprintf("workspaces/%s/layergroups/%s", esc(ws), esc(name))
		}
		g := &GroupData{
			Name: name, Key: id, Path: path, Global: global,
			Doc: struct {
				Source     string     `json:"source"`
				Schema     string     `json:"schema"`
				LayerGroup jdbcObject `json:"layerGroup"`
			}{"jdbcconfig", c.schema, jdbcObject{id, xml}},
		}
		for _, p := range root.child("publishables").children("published") {
			g.Members = append(g.Members, GroupMember{Group: p.attrs["type"] == "layerGroup", Key: p.val("id")})
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

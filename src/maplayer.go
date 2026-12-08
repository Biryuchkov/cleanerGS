package main

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"cleanergs/util"
)

// cleanMapLayers удаляет из таблицы "map"."layer" (БД PGDATABASE) строки, ссылающиеся на
// отсутствующие в GeoServer слои рабочей области: поле workspace = GSWORKSPACE, имя слоя в поле name.
// Перед удалением строки дописываются в ./deleted-map-layer/deleted.csv.
func (r *run) cleanMapLayers() {
	ident := pgx.Identifier{mapLayerSchema, mapLayerTable}.Sanitize()
	fail := func(format string, a ...any) {
		logf("[ОШИБКА] таблица %s: %s", ident, fmt.Sprintf(format, a...))
		r.st.errors++
	}

	ctx, cancel := ctx60()
	defer cancel()
	conn, err := r.pg.Conn(ctx)
	if err != nil {
		fail("%v", err)
		return
	}
	var exists bool
	if err := conn.QueryRow(ctx, "SELECT to_regclass($1) IS NOT NULL", ident).Scan(&exists); err != nil {
		fail("%v", err)
		return
	}
	if !exists {
		logf("[ПРОПУСК] таблица %s не найдена в БД '%s'", ident, r.pg.Database())
		return
	}

	// столбцы таблицы - сохраняем строки целиком, не зная схему заранее
	rows, err := conn.Query(ctx, "SELECT * FROM "+ident+" LIMIT 0")
	if err != nil {
		fail("%v", err)
		return
	}
	var cols []string
	for _, fd := range rows.FieldDescriptions() {
		cols = append(cols, fd.Name)
	}
	rows.Close()
	if !slices.Contains(cols, "workspace") || !slices.Contains(cols, "name") {
		fail("нет столбцов workspace и name (есть: %s)", strings.Join(cols, ", "))
		return
	}
	var sel []string
	for _, c := range cols {
		sel = append(sel, pgx.Identifier{c}.Sanitize()+"::text")
	}
	selList := strings.Join(sel, ", ")

	// слои и группы слоёв, существующие в GeoServer после очистки
	layers, err := r.cat.LayerNames(r.ws)
	if err != nil {
		fail("не удалось получить список слоёв GeoServer, строки не проверяются: %v", err)
		return
	}
	groups, err := r.cat.LayerGroups(r.ws)
	if err != nil {
		fail("не удалось получить список групп слоёв GeoServer, строки не проверяются: %v", err)
		return
	}
	present := map[string]bool{}
	for _, n := range layers {
		present[n] = !r.gone[n]
	}
	for _, g := range groups {
		present[g.Name] = !r.gone[g.Name]
	}

	counts, err := conn.Query(ctx, `SELECT "name"::text, count(*) FROM `+ident+` WHERE "workspace"::text = $1 AND "name" IS NOT NULL GROUP BY 1 ORDER BY 1`, r.ws)
	if err != nil {
		fail("%v", err)
		return
	}
	var names []string
	rowsOf := map[string]int{}
	for counts.Next() {
		var n string
		var c int64
		if err := counts.Scan(&n, &c); err != nil {
			counts.Close()
			fail("%v", err)
			return
		}
		names = append(names, n)
		rowsOf[n] = int(c)
	}
	counts.Close()
	if err := counts.Err(); err != nil {
		fail("%v", err)
		return
	}
	logf("Слоёв в %s для рабочей области %s: %d", ident, r.ws, len(names))

	var missing []string
	for _, name := range names {
		if util.Stopping() {
			logf("[ОСТАНОВКА] запрошена остановка: остальные строки %s не проверены", ident)
			return
		}
		if present[name] || present[strings.TrimPrefix(name, r.ws+":")] {
			continue
		}
		logf("[УДАЛЕНИЕ] строка %s: слой %s:%s отсутствует в GeoServer", ident, r.ws, name)
		missing = append(missing, name)
	}
	if len(missing) == 0 {
		return
	}
	if r.dry {
		rows := 0
		for _, name := range missing {
			rows += rowsOf[name]
		}
		logf("    (dry-run) сохранить строки (%d) в CSV (%s) и удалить их из таблицы", rows, r.meta.Describe())
		r.st.mapRows += rows
		return
	}
	n, err := r.moveMapRows(conn, ident, selList, cols, missing)
	if err != nil {
		fail("%v", err)
		return
	}
	logf("    строк сохранено в CSV и удалено из таблицы: %d", n)
	r.st.mapRows += n
}

// moveMapRows в одной транзакции читает строки всех отсутствующих слоёв, сохраняет их одним CSV
// (локально - дописывает в deleted-map-layer/deleted.csv, в S3 - новый объект на проход) и удаляет из таблицы.
// Если сохранение не удалось, транзакция откатывается и ничего не удаляется.
func (r *run) moveMapRows(conn *pgx.Conn, ident, selList string, cols []string, names []string) (int, error) {
	ctx, cancel := ctx60()
	defer cancel()
	tx, err := conn.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(context.Background())

	where := ` WHERE "workspace"::text = $1 AND "name"::text = ANY($2)`
	rows, err := tx.Query(ctx, "SELECT "+selList+" FROM "+ident+where+" FOR UPDATE", r.ws, names)
	if err != nil {
		return 0, err
	}
	var recs [][]string
	for rows.Next() {
		vals := make([]*string, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			rows.Close()
			return 0, err
		}
		rec := make([]string, len(cols))
		for i, v := range vals {
			if v != nil {
				rec[i] = *v
			}
		}
		recs = append(recs, rec)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if len(recs) == 0 {
		return 0, nil
	}
	where2, err := r.meta.SaveCSV(mapLayerDir, r.ws, cols, recs)
	if err != nil {
		return 0, fmt.Errorf("сохранение CSV: %w", err)
	}
	logf("    CSV с удаляемыми строками: %s", where2)
	ct, err := tx.Exec(ctx, "DELETE FROM "+ident+where, r.ws, names)
	if err != nil {
		return 0, err
	}
	if int(ct.RowsAffected()) != len(recs) {
		return 0, fmt.Errorf("удалено строк %d, сохранено %d; транзакция отменена", ct.RowsAffected(), len(recs))
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return len(recs), nil
}

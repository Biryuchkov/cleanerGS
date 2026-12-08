package main

import (
	"context"
	"encoding/csv"
	"fmt"
	"os"
	"path/filepath"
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

	for _, name := range names {
		if util.Stopping() {
			logf("[ОСТАНОВКА] запрошена остановка: остальные строки %s не проверены", ident)
			return
		}
		if present[name] || present[strings.TrimPrefix(name, r.ws+":")] {
			continue
		}
		logf("[УДАЛЕНИЕ] строка %s: слой %s:%s отсутствует в GeoServer", ident, r.ws, name)
		if r.dry {
			logf("    (dry-run) дописать строки (%d) в %s и удалить их из таблицы", rowsOf[name], filepath.Join(mapLayerDir, mapLayerCSV))
			r.st.mapRows += rowsOf[name]
			continue
		}
		n, err := r.moveMapRows(conn, ident, selList, cols, name)
		if err != nil {
			fail("слой %s:%s: %v", r.ws, name, err)
			continue
		}
		logf("    строк сохранено в CSV и удалено из таблицы: %d", n)
		r.st.mapRows += n
	}
}

// moveMapRows в одной транзакции читает строки слоя, дописывает их в CSV и удаляет из таблицы.
// Если запись в CSV не удалась, транзакция откатывается и ничего не удаляется.
func (r *run) moveMapRows(conn *pgx.Conn, ident, selList string, cols []string, name string) (int, error) {
	ctx, cancel := ctx60()
	defer cancel()
	tx, err := conn.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(context.Background())

	where := ` WHERE "workspace"::text = $1 AND "name"::text = $2`
	rows, err := tx.Query(ctx, "SELECT "+selList+" FROM "+ident+where+" FOR UPDATE", r.ws, name)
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
	if err := appendCSV(filepath.Join(mapLayerDir, mapLayerCSV), cols, recs); err != nil {
		return 0, fmt.Errorf("запись в CSV: %w", err)
	}
	ct, err := tx.Exec(ctx, "DELETE FROM "+ident+where, r.ws, name)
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

// appendCSV дописывает строки в CSV-файл; заголовок пишется в новый файл, а в существующем
// должен совпадать со столбцами таблицы.
func appendCSV(path string, header []string, recs [][]string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if st, err := os.Stat(path); err == nil && st.Size() > 0 {
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		first, err := csv.NewReader(f).Read()
		f.Close()
		if err != nil {
			return fmt.Errorf("не удалось прочитать заголовок %s: %w", path, err)
		}
		if !slices.Equal(first, header) {
			return fmt.Errorf("заголовок %s (%s) не совпадает со столбцами таблицы (%s)",
				path, strings.Join(first, ","), strings.Join(header, ","))
		}
		header = nil
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644)
	if err != nil {
		return err
	}
	w := csv.NewWriter(f)
	if header != nil {
		w.Write(header)
	}
	for _, rec := range recs {
		w.Write(rec)
	}
	w.Flush()
	if err := w.Error(); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

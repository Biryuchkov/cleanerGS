package main

import (
	"fmt"
	"sort"

	"cleanergs/util"
)

// hasWorking сообщает, есть ли в группе (с учётом вложенных групп) хотя бы один слой,
// не признанный неработающим. Вложенные группы вне рабочей области не оцениваются и
// считаются рабочими.
func (r *run) hasWorking(g *GroupData, byKey map[string]*GroupData, visiting map[string]bool) bool {
	if visiting[g.Key] {
		return false
	}
	visiting[g.Key] = true
	defer delete(visiting, g.Key)
	for _, m := range g.Members {
		if !m.Group {
			if !r.broken[m.Key] {
				return true
			}
			continue
		}
		sub, ok := byKey[m.Key]
		if !ok || r.hasWorking(sub, byKey, visiting) {
			return true
		}
	}
	return false
}

// cleanGroups удаляет группы слоёв рабочей области, в которых не осталось рабочих слоёв.
func (r *run) cleanGroups() {
	groups, err := r.cat.LayerGroups(r.ws)
	if err != nil {
		logf("[ОШИБКА] чтение групп слоёв: %v", err)
		r.st.errors++
		return
	}
	logf("Групп слоёв в рабочей области: %d", len(groups))
	sort.Slice(groups, func(i, j int) bool { return groups[i].Name < groups[j].Name })

	byKey := map[string]*GroupData{}
	parents := map[string][]string{}
	for _, g := range groups {
		byKey[g.Key] = g
		for _, m := range g.Members {
			if m.Group {
				parents[m.Key] = append(parents[m.Key], g.Key)
			}
		}
	}
	dead := map[string]bool{}
	var queue []*GroupData
	for _, g := range groups {
		if r.hasWorking(g, byKey, map[string]bool{}) {
			logf("[OK] группа слоёв %s: есть рабочие слои", g.Name)
			continue
		}
		dead[g.Key] = true
		queue = append(queue, g)
	}

	done := map[string]bool{}
	for len(queue) > 0 {
		var next []*GroupData
		progressed := false
		for _, g := range queue {
			if util.Stopping() {
				logf("[ОСТАНОВКА] запрошена остановка: оставшиеся группы слоёв не обработаны")
				return
			}
			blocked, alive := false, ""
			for _, p := range parents[g.Key] {
				switch {
				case !dead[p]:
					alive = byKey[p].Name
				case !done[p]:
					blocked = true
				}
			}
			if alive != "" {
				logf("[ПРОПУСК] группа слоёв %s: нет рабочих слоёв, но она входит в группу %s, где есть рабочие слои; удалите её из этой группы вручную", g.Name, alive)
				r.st.unknown++
				done[g.Key] = true
				progressed = true
				continue
			}
			if blocked { // сначала нужно удалить группу, в которую она входит
				next = append(next, g)
				continue
			}
			r.deleteGroup(g)
			done[g.Key] = true
			progressed = true
		}
		if !progressed {
			for _, g := range next {
				logf("[ОШИБКА] группа слоёв %s: циклическая вложенность, удалить автоматически нельзя", g.Name)
				r.st.errors++
			}
			return
		}
		queue = next
	}
}

func (r *run) deleteGroup(g *GroupData) {
	logf("[УДАЛЕНИЕ] группа слоёв %s: нет реальных рабочих слоёв (%s)", g.Name, describeMembers(g))
	if r.dry {
		r.gone[g.Name] = true
		logf("    (dry-run) сохранить группу в %s и удалить", groupsDir)
		r.st.groups++
		return
	}
	p, err := saveJSON(groupsDir, g.Name, g.Doc, false)
	if err == nil {
		logf("    метаданные группы: %s", p)
		err = r.gs.Delete(fmt.Sprintf("workspaces/%s/layergroups/%s", esc(r.ws), esc(g.Name)), false)
	}
	if err != nil {
		logf("[ОШИБКА] группа слоёв %s: %v", g.Name, err)
		r.st.errors++
		return
	}
	logf("    группа слоёв удалена")
	r.st.groups++
}

func describeMembers(g *GroupData) string {
	if len(g.Members) == 0 {
		return "группа пуста"
	}
	layers, groups := 0, 0
	for _, m := range g.Members {
		if m.Group {
			groups++
		} else {
			layers++
		}
	}
	return fmt.Sprintf("слоёв: %d, вложенных групп: %d, все неработающие или пустые", layers, groups)
}

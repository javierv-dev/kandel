//go:build e2e

package e2e

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// oldBinary copia el binario publicado a la carpeta de la suite y comprueba su versión en un
// entorno aislado. Sin E2E_OLD_KANDEL, la prueba se omite.
func oldBinary(t *testing.T, w *world) string {
	t.Helper()
	src := os.Getenv("E2E_OLD_KANDEL")
	if src == "" {
		t.Skip("define E2E_OLD_KANDEL con una copia de kandel 9.12.1")
	}
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp(binDir, "old-")
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, exeName("kandel"))
	if err := os.WriteFile(bin, data, 0o755); err != nil {
		t.Fatal(err)
	}
	out := w.node("version-antigua", bin).mustRun("version")
	if !strings.Contains(out, "9.12.1") {
		t.Fatalf("se esperaba la versión 9.12.1:\n%s", out)
	}
	return bin
}

// Escenario 10a: hub nuevo con una PC antigua y una nueva.
func TestS10aNewHubMixedPCs(t *testing.T) {
	forModes(t, bothModes, func(t *testing.T, w *world, _ *hub, bin, _ string) {
		old, cur := w.node("pc-antigua", oldBinary(t, w)), w.node("pc-nueva", bin)
		old.save("antigua1")
		old.save("antigua2")
		cur.save("nueva1")
		cur.save("nueva2")
		converge(old, cur)
		same(t, old, cur)

		nextSecond()
		old.update("nueva1", "editada en la antigua")
		old.delete("nueva2")
		cur.update("antigua1", "editada en la nueva")
		cur.delete("antigua2")
		converge(old, cur)
		cur.sync()
		same(t, old, cur)
		cur.live("nueva1", "editada en la antigua")
		cur.deleted("nueva2")
		old.live("antigua1", "editada en la nueva")
		old.deleted("antigua2")

		nextSecond()
		cur.restore("antigua2")
		converge(cur, old)
		same(t, old, cur)
		old.live("antigua2", "antigua2")

		// La restauración hecha por la versión antigua no viaja (P3, corregido solo en la nueva):
		// se registra, no se exige.
		nextSecond()
		old.restore("nueva2")
		converge(old, cur)
		m, _ := cur.find("nueva2")
		t.Logf("restauración desde la PC antigua: en la nueva borrada=%v (limitación conocida de 9.12.1)", m.Deleted)
		old.live("nueva2", "nueva2")
	})
}

// Escenario 10b: hub antiguo con dos PC nuevas.
func TestS10bOldHubNewPCs(t *testing.T) {
	t.Parallel()
	bin := currentBinary(t)
	w := newWorld(t)
	h := w.hub(oldBinary(t, w), legacy)
	a, b := w.node("pc-a", bin), w.node("pc-b", bin)
	a.save("a1")
	a.save("a2")
	b.save("b1")
	converge(a, b)
	same(t, a, b)
	t.Log(a.mustRun("sync", "status"))

	nextSecond()
	a.update("b1", "editada en A")
	a.delete("a2")
	converge(a, b)
	same(t, a, b)
	b.live("b1", "editada en A")
	b.deleted("a2")

	nextSecond()
	a.restore("a2")
	converge(a, b)
	same(t, a, b)
	b.live("a2", "a2")

	h.stop()
	b.save("sin-hub")
	h.start()
	converge(b, a)
	same(t, a, b)
	a.live("sin-hub", "sin-hub")
	c := w.node("pc-c", bin)
	c.sync()
	sameLive(t, a, c)
}

func (n *node) dump(query string) string {
	n.w.t.Helper()
	var out []string
	n.query(query, func(r *sql.Rows) error {
		cols, err := r.Columns()
		if err != nil {
			return err
		}
		values := make([]any, len(cols))
		for i := range values {
			values[i] = new(sql.NullString)
		}
		if err := r.Scan(values...); err != nil {
			return err
		}
		var row []string
		for _, v := range values {
			row = append(row, v.(*sql.NullString).String)
		}
		out = append(out, strings.Join(row, "|"))
		return nil
	})
	return strings.Join(out, "\n")
}

// Escenario 10c: base creada y usada por la versión antigua, abierta después con la nueva.
func TestS10cUpgradeKeepsData(t *testing.T) {
	const (
		rows    = `SELECT sync_id, title, content, created_at, updated_at, deleted_at FROM memories ORDER BY id`
		cursors = `SELECT target, cursor FROM sync_cursor ORDER BY target`
		version = `PRAGMA user_version`
	)
	for _, mode := range bothModes {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			bin := currentBinary(t)
			w := newWorld(t)
			oldBin := oldBinary(t, w)
			h := w.hub(oldBin, legacy)
			pc := w.node("pc", oldBin)
			pc.save("queda")
			pc.save("restaurada")
			pc.save("borrada")
			pc.sync()
			nextSecond()
			pc.delete("restaurada")
			pc.delete("borrada")
			pc.sync()
			nextSecond()
			pc.restore("restaurada")
			pc.sync()
			pc.save("sin-subir")

			memBefore, curBefore := pc.dump(rows), pc.dump(cursors)
			if v := pc.dump(version); v != "10" || curBefore == "" {
				t.Fatalf("base antigua inesperada: esquema=%s cursor=%q", v, curBefore)
			}

			// Se actualizan el hub (mismos datos y puerto) y la PC.
			h.stop()
			h.bin, h.mode = bin, mode
			h.start()
			pc.bin = bin
			t.Log(pc.mustRun("sync", "status"))
			if got := pc.dump(version); got != "11" {
				t.Errorf("esquema tras abrir con la nueva = %s", got)
			}
			if got := pc.dump(rows); got != memBefore {
				t.Errorf("la migración cambió las memorias:\nantes:\n%s\ndespués:\n%s", memBefore, got)
			}
			if got := pc.dump(cursors); got != curBefore {
				t.Errorf("la migración cambió el cursor: antes %q, después %q", curBefore, got)
			}

			pc.sync()
			pc.sync()
			pc.live("queda", "queda")
			pc.live("restaurada", "restaurada")
			pc.live("sin-subir", "sin-subir")
			pc.deleted("borrada")
			t.Logf("cursor antes=%q después=%q", curBefore, pc.dump(cursors))

			other := w.node("pc-otra", bin)
			other.sync()
			other.live("queda", "queda")
			other.live("sin-subir", "sin-subir")
			other.notLive("borrada")

			// El hub conservado aún tiene el borrado, más nuevo que la restauración antigua (P3): debe
			// avisarse como choque y poder resolverse conservando la versión local.
			count := pc.conflicts()
			t.Logf("choques tras actualizar (%s): %d", mode, count)
			if _, ok := other.find("restaurada"); !ok || count > 0 {
				var key string
				pc.query(`SELECT sync_id FROM sync_conflicts LIMIT 1`, func(r *sql.Rows) error { return r.Scan(&key) })
				if key == "" {
					t.Fatalf("la restaurada no llega a otra PC y no hay choque (%s)", mode)
				}
				t.Log(pc.mustRun("sync", "conflicts", "--keep", key))
				pc.sync()
				other.sync()
			}
			other.live("restaurada", "restaurada")
			pc.live("restaurada", "restaurada")
		})
	}
}

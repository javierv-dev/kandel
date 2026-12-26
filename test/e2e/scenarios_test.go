//go:build e2e

package e2e

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Escenario 1: A y B empiezan con memorias distintas y terminan con las mismas.
func TestS1Converge(t *testing.T) {
	forModes(t, bothModes, func(t *testing.T, w *world, _ *hub, bin, _ string) {
		a, b := w.node("pc-a", bin), w.node("pc-b", bin)
		a.save("a1")
		a.save("a2")
		b.save("b1")
		converge(a, b)
		same(t, a, b)
		for _, name := range []string{"a1", "a2", "b1"} {
			a.live(name, name)
			b.live(name, name)
		}
	})
}

// Escenario 2: crear, editar, borrar y restaurar en una PC se refleja en la otra. A escribe por la
// API del daemon (la restauración, por MCP, porque la API no la ofrece); B, todo por MCP.
func TestS2CreateEditDeleteRestore(t *testing.T) {
	forModes(t, bothModes, func(t *testing.T, w *world, _ *hub, bin, _ string) {
		a, b := w.node("pc-a", bin), w.node("pc-b", bin)
		a.daemon()
		for _, name := range []string{"x", "y"} {
			a.api("POST", "/memories", map[string]any{"title": title(name), "content": content(name),
				"project": project, "type": "discovery"}, 201)
		}
		converge(a, b)
		same(t, a, b)

		nextSecond()
		a.api("PATCH", fmt.Sprintf("/memories/%d", a.id("x")), map[string]any{"content": content("x editada en A")}, 200)
		a.api("DELETE", fmt.Sprintf("/memories/%d", a.id("y")), nil, 204)
		a.save("z")
		converge(a, b)
		same(t, a, b)
		b.live("x", "x editada en A")
		b.deleted("y")
		b.live("z", "z")

		nextSecond()
		a.restore("y")
		converge(a, b)
		same(t, a, b)
		b.live("y", "y")

		// En sentido contrario.
		nextSecond()
		b.update("x", "x editada en B")
		b.delete("z")
		b.save("w")
		converge(b, a)
		same(t, a, b)
		a.live("x", "x editada en B")
		a.deleted("z")
		a.live("w", "w")

		nextSecond()
		b.restore("z")
		converge(b, a)
		same(t, a, b)
		a.live("z", "z")
		if c := a.conflicts() + b.conflicts(); c != 0 {
			t.Errorf("no debía haber choques: %d", c)
		}
	})
}

// Escenario 3: se reinicia el hub y A sincroniza primero; B no pierde nada.
func TestS3HubRestartASyncsFirst(t *testing.T) {
	forModes(t, bothModes, func(t *testing.T, w *world, h *hub, bin, _ string) {
		a, b := w.node("pc-a", bin), w.node("pc-b", bin)
		a.save("a1")
		b.save("b1")
		converge(a, b)
		same(t, a, b)

		h.restart()
		// A publica más filas que el cursor de B: es el caso que antes pasaba inadvertido.
		for i := range 4 {
			a.save(fmt.Sprintf("nueva-a%d", i))
		}
		b.save("nueva-b")
		a.sync()
		b.sync()
		a.sync()
		same(t, a, b)
		for _, name := range []string{"a1", "b1", "nueva-a0", "nueva-a3", "nueva-b"} {
			a.live(name, name)
			b.live(name, name)
		}
		// Una PC vacía comprueba que el hub quedó completo.
		c := w.node("pc-c", bin)
		c.sync()
		same(t, a, c)
	})
}

// Escenario 4: B trabaja con el hub apagado y se pone al día después.
func TestS4WorkOffline(t *testing.T) {
	forModes(t, bothModes, func(t *testing.T, w *world, h *hub, bin, _ string) {
		a, b := w.node("pc-a", bin), w.node("pc-b", bin)
		a.save("base1")
		a.save("base2")
		converge(a, b)

		h.stop()
		nextSecond()
		b.save("sin-hub")
		b.update("base1", "base1 editada sin hub")
		b.delete("base2")
		if out, err := b.run("sync"); err == nil {
			t.Errorf("con el hub apagado, sync debía fallar: %s", out)
		} else {
			t.Logf("sync sin hub: %s", strings.TrimSpace(out))
		}
		a.save("de-a")

		h.start()
		b.sync()
		a.sync()
		b.sync()
		same(t, a, b)
		a.live("sin-hub", "sin-hub")
		a.live("base1", "base1 editada sin hub")
		a.deleted("base2")
		b.live("de-a", "de-a")
	})
}

// Escenario 5: ambas editan la misma memoria; queda la más reciente, suba quien suba primero.
func TestS5ConcurrentEdits(t *testing.T) {
	forModes(t, bothModes, func(t *testing.T, w *world, _ *hub, bin, _ string) {
		a, b := w.node("pc-a", bin), w.node("pc-b", bin)
		a.save("reciente-primero")
		a.save("antigua-primero")
		converge(a, b)

		nextSecond()
		a.update("reciente-primero", "vieja de A")
		nextSecond()
		b.update("reciente-primero", "nueva de B")
		b.sync()
		a.sync()
		same(t, a, b)
		a.live("reciente-primero", "nueva de B")

		nextSecond()
		a.update("antigua-primero", "vieja de A")
		nextSecond()
		b.update("antigua-primero", "nueva de B")
		a.sync()
		b.sync()
		a.sync()
		same(t, a, b)
		a.live("antigua-primero", "nueva de B")
		b.live("antigua-primero", "nueva de B")
		t.Logf("choques en la bandeja: A=%d B=%d", a.conflicts(), b.conflicts())
	})
}

// Escenario 6 (solo relay): tras apagar el hub, ningún archivo suyo contiene memorias.
func TestS6RelayLeavesNoFiles(t *testing.T) {
	forModes(t, []string{relay}, func(t *testing.T, w *world, h *hub, bin, _ string) {
		a, b := w.node("pc-a", bin), w.node("pc-b", bin)
		a.save("secreta-a")
		b.save("secreta-b")
		converge(a, b)
		same(t, a, b)
		h.stop()

		all, marked := filesWithMarker(t, h.base())
		t.Logf("archivos del hub tras apagarlo: %v", all)
		if len(marked) != 0 {
			t.Errorf("el hub relay dejó memorias en: %v", marked)
		}
		for _, name := range all {
			if strings.HasPrefix(filepath.Base(name), "hub.db") || strings.HasPrefix(filepath.Base(name), "hub-") {
				t.Errorf("el hub relay no debía crear %s", name)
			}
		}
		// Control: la misma búsqueda sí encuentra la marca donde debe estar.
		if _, control := filesWithMarker(t, a.data()); len(control) == 0 {
			t.Error("la búsqueda de la marca no encuentra nada ni en la PC A")
		}
	})
}

// Escenario 7 (solo backup): se borra la base de A y la recupera al sincronizar.
func TestS7BackupRecoversLostPC(t *testing.T) {
	forModes(t, []string{backup}, func(t *testing.T, w *world, _ *hub, bin, _ string) {
		a, b := w.node("pc-a", bin), w.node("pc-b", bin)
		a.save("a1")
		a.save("a2")
		a.save("borrada")
		b.save("b1")
		converge(a, b)
		nextSecond()
		a.delete("borrada")
		a.update("a2", "a2 editada")
		converge(a, b)
		same(t, a, b)

		files, err := filepath.Glob(filepath.Join(a.data(), "kandel.db*"))
		if err != nil || len(files) == 0 {
			t.Fatalf("no hay base de A: %v", err)
		}
		for _, f := range files {
			if err := os.Remove(f); err != nil {
				t.Fatal(err)
			}
		}
		a.sync()
		// La base nueva no recibe la fila de lo borrado: se comparan las memorias vivas.
		sameLive(t, a, b)
		a.live("a1", "a1")
		a.live("a2", "a2 editada")
		a.live("b1", "b1")
		a.notLive("borrada")
		b.sync()
		b.deleted("borrada")
	})
}

// Escenario 8 (solo backup): copia en marcha, más cambios, restauración y las PC reponen.
func TestS8BackupAndRestore(t *testing.T) {
	forModes(t, []string{backup}, func(t *testing.T, w *world, h *hub, bin, _ string) {
		a, b := w.node("pc-a", bin), w.node("pc-b", bin)
		a.save("editada")
		a.save("borrada")
		b.save("restaurada")
		converge(a, b)

		dest := filepath.Join(w.root, "copia.db")
		t.Log(h.mustRun("hub", "backup", dest))

		nextSecond()
		a.update("editada", "editada tras la copia")
		a.delete("borrada")
		a.save("nueva-a")
		b.save("nueva-b")
		b.delete("restaurada")
		converge(a, b)
		nextSecond()
		b.restore("restaurada")
		converge(b, a)
		same(t, a, b)
		want := a.snapshot()

		if out, err := h.run("hub", "restore", dest); err == nil {
			t.Errorf("restore con el hub en marcha debía fallar: %s", out)
		} else {
			t.Logf("restore en marcha: %s", strings.TrimSpace(out))
		}
		h.stop()
		t.Log(h.mustRun("hub", "restore", dest))
		h.start()

		// Control: antes de que las PC sincronicen, el hub tiene el contenido de la copia.
		old := w.node("pc-antes", bin)
		old.sync()
		old.live("editada", "editada")
		old.live("borrada", "borrada")
		old.notLive("nueva-a")

		a.sync()
		b.sync()
		a.sync()
		same(t, a, b)
		if d := diff(want, a.snapshot()); d != "" {
			t.Errorf("A cambió al reponer:\n%s", d)
		}
		after := w.node("pc-despues", bin)
		after.sync()
		sameLive(t, a, after)
		after.live("editada", "editada tras la copia")
		after.live("restaurada", "restaurada")
		after.notLive("borrada")
	})
}

// Escenario 9: con sync_auto, el daemon de B recibe lo de A sin `kandel sync`, también tras
// reiniciar el hub.
func TestS9TimerSync(t *testing.T) {
	forModes(t, bothModes, func(t *testing.T, w *world, h *hub, bin, _ string) {
		auto := []string{"KANDEL_SYNC_AUTO=true", "KANDEL_SYNC_INTERVAL=1s"}
		a, b := w.node("pc-a", bin, auto...), w.node("pc-b", bin, auto...)
		a.daemon()
		b.daemon()
		// Se ejecuta antes de detener los daemons: deja datos para entender una espera agotada.
		t.Cleanup(func() {
			if t.Failed() {
				diagnose(t, h, a, b)
			}
		})
		received := func(n *node, name string) func() bool {
			return func() bool { m, ok := n.find(name); return ok && !m.Deleted }
		}
		a.save("primera")
		b.save("de-b")
		waitFor(t, 20*time.Second, "que B reciba la primera", received(b, "primera"))
		waitFor(t, 20*time.Second, "que A reciba la de B", received(a, "de-b"))

		h.restart()
		a.save("tras-reinicio")
		waitFor(t, 20*time.Second, "que B reciba lo posterior al reinicio", received(b, "tras-reinicio"))
		same(t, a, b)
		// El hub reiniciado vuelve a tener todo, también lo anterior al reinicio.
		c := w.node("pc-c", bin)
		waitFor(t, 20*time.Second, "que el hub quede completo", func() bool {
			c.sync()
			return len(c.snapshot()) == 3
		})
		same(t, a, c)
	})
}

func diagnose(t *testing.T, h *hub, nodes ...*node) {
	t.Helper()
	client := http.Client{Timeout: 3 * time.Second}
	probe := func(name, url string) {
		at := time.Now()
		resp, err := client.Get(url)
		if err == nil {
			resp.Body.Close()
		}
		t.Logf("diagnóstico %s %s: error=%v en %s", name, url, err, time.Since(at))
	}
	probe("hub", fmt.Sprintf("http://127.0.0.1:%d/healthz", h.w.hubPort))
	for _, n := range nodes {
		probe(n.name, fmt.Sprintf("http://127.0.0.1:%d/health", n.port))
		t.Logf("diagnóstico %s a las %s: cursor=%q pendientes=%q memorias=%q", n.name, time.Now().Format("15:04:05"),
			n.dump(`SELECT cursor, hub_id, published_hub_id FROM sync_cursor`),
			n.dump(`SELECT entity, op, occurred_at FROM sync_mutations WHERE acked_at IS NULL`),
			n.dump(`SELECT title FROM memories`))
	}
}

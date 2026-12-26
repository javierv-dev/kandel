package service_test

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/javierv-dev/kandel/internal/domain"
	"github.com/javierv-dev/kandel/internal/service"
)

func (pc *testPC) edit(syncID, content string) {
	pc.t.Helper()
	local := pc.live(syncID)
	if local == nil {
		pc.t.Fatalf("%s no está viva: no se puede editar", syncID)
	}
	if _, err := pc.memories.Update(context.Background(), local.ID, service.UpdateInput{Content: &content}); err != nil {
		pc.t.Fatalf("Update: %v", err)
	}
}

func (pc *testPC) pull() service.PullResult {
	pc.t.Helper()
	res, err := pc.sync.Pull(context.Background())
	if err != nil {
		pc.t.Fatalf("Pull: %v", err)
	}
	return res
}

func (pc *testPC) autoPull() service.PullResult {
	pc.t.Helper()
	res, _, err := pc.sync.AutoPull(context.Background())
	if err != nil {
		pc.t.Fatalf("AutoPull: %v", err)
	}
	return res
}

func (pc *testPC) keepLocal(syncID string) { pc.t.Helper(); pc.resolve(syncID, false) }

func (pc *testPC) resolve(syncID string, takeRemote bool) {
	pc.t.Helper()
	if err := pc.sync.ResolveConflict(context.Background(), syncID, takeRemote); err != nil {
		pc.t.Fatalf("ResolveConflict: %v", err)
	}
}

// clash deja a B con un choque: editó (o borró) la misma memoria que A, y A después.
func clash(t *testing.T, a, b *testPC, change func(syncID string)) string {
	t.Helper()
	m := a.save("compartida")
	a.syncNow()
	b.syncNow()
	b.clock.advance(time.Hour)
	change(m.SyncID)
	a.clock.advance(2 * time.Hour)
	a.edit(m.SyncID, "versión de A")
	a.syncNow()
	if res := b.pull(); res.Conflicts != 1 {
		t.Fatalf("se esperaba 1 choque en B: %+v", res)
	}
	return m.SyncID
}

// TestConservarLaLocalGanaEnLasDosPC: lo que el usuario decide conservar se publica como cambio nuevo;
// si no, la próxima bajada completa lo pisaría.
func TestConservarLaLocalGanaEnLasDosPC(t *testing.T) {
	h := newTestHub(t)
	a, b := newTestPC(t, h, twoPCStart), newTestPC(t, h, twoPCStart)
	id := clash(t, a, b, func(id string) { b.edit(id, "versión de B") })
	b.keepLocal(id)

	b.syncNow()
	a.syncNow()
	h.wipe()
	a.syncNow()
	b.syncNow()
	if got := b.live(id); got == nil || got.Content != "versión de B" {
		t.Errorf("B perdió la versión que el usuario conservó: %+v", got)
	}
	assertSamePCs(t, a, b)
}

func TestConservarElBorradoLocalGanaEnLasDosPC(t *testing.T) {
	h := newTestHub(t)
	a, b := newTestPC(t, h, twoPCStart), newTestPC(t, h, twoPCStart)
	id := clash(t, a, b, func(id string) { b.delete(b.live(id).ID) })
	b.keepLocal(id)

	b.syncNow()
	a.syncNow()
	if a.live(id) != nil || b.live(id) != nil {
		t.Error("el borrado conservado debe valer en las dos PC")
	}
}

// TestChoqueSinResolverSobreviveAUnaBajadaCompleta: con la cola ya subida, solo la bandeja recuerda que
// esa memoria espera una decisión.
func TestChoqueSinResolverSobreviveAUnaBajadaCompleta(t *testing.T) {
	h := newTestHub(t)
	a, b := newTestPC(t, h, twoPCStart), newTestPC(t, h, twoPCStart)
	id := clash(t, a, b, func(id string) { b.edit(id, "versión de B") })
	b.syncNow()

	h.wipe()
	a.syncNow()
	b.syncNow()
	if got := b.live(id); got == nil || got.Content != "versión de B" {
		t.Errorf("se pisó una memoria con un choque sin resolver: %+v", got)
	}
}

// TestActualizarNoPisaLoQueDifiereDelHub: al actualizar se baja todo una vez. Una fila que ya se había
// recibido y no quedó aplicada (se conservó la local, o se restauró con una versión anterior) debe
// preguntarse, no aplicarse.
func TestActualizarNoPisaLoQueDifiereDelHub(t *testing.T) {
	h := newTestHub(t)
	a, b := newTestPC(t, h, twoPCStart), newTestPC(t, h, twoPCStart)
	id := clash(t, a, b, func(id string) { b.edit(id, "versión de B") })
	b.syncNow()
	// Así resolvía --keep la versión anterior: solo quitaba el aviso.
	if err := b.syncRepo.DeleteConflict(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	fresh := a.save("nueva de A")
	a.edit(fresh.SyncID, "nueva de A, editada")
	a.syncNow()
	b.forgetHubID()

	res := b.autoPull()
	if got := b.live(id); got == nil || got.Content != "versión de B" {
		t.Errorf("actualizar pisó la versión conservada: %+v", got)
	}
	if res.Conflicts != 1 {
		t.Errorf("la diferencia debe quedar como choque: %+v", res)
	}
	if b.live(fresh.SyncID) == nil {
		t.Error("lo que nunca se había recibido debe aplicarse")
	}
}

// TestCambiosTrasRestaurarConRelojAdelantado: restaurar puede dejar updated_at en el futuro de esta PC.
// Los cambios siguientes deben ganar igual. La pausa 0 cubre cambios en el mismo segundo.
func TestCambiosTrasRestaurarConRelojAdelantado(t *testing.T) {
	for name, skew := range map[string]time.Duration{"adelantado": 10 * time.Minute, "mismo segundo": 0} {
		t.Run(name, func(t *testing.T) {
			h := newTestHub(t)
			a, b := newTestPC(t, h, twoPCStart), newTestPC(t, h, twoPCStart.Add(skew))
			m := a.save("x")
			a.syncNow()
			b.syncNow()
			b.delete(b.live(m.SyncID).ID)
			b.syncNow()
			a.syncNow()

			a.restore(m.ID)
			a.syncNow()
			b.syncNow()
			a.edit(m.SyncID, "editada tras restaurar")
			a.syncNow()
			b.syncNow()
			assertSamePCs(t, a, b)
			if got := b.live(m.SyncID); got == nil || got.Content != "editada tras restaurar" {
				t.Errorf("la edición no llegó a B: %+v", got)
			}

			a.delete(m.ID)
			a.syncNow()
			b.syncNow()
			if a.live(m.SyncID) != nil || b.live(m.SyncID) != nil {
				t.Error("el borrado posterior no llegó a las dos PC")
			}
		})
	}
}

// TestAutoPullConHubAntiguoPublicaLaPrimeraVez también cubre una publicación fallida: debe repetirse.
func TestAutoPullConHubAntiguoPublicaLaPrimeraVez(t *testing.T) {
	h := newTestHub(t)
	h.legacy()
	a, b := newTestPC(t, h, twoPCStart), newTestPC(t, h, twoPCStart)
	b.save("de B")
	b.syncNow()
	a.insertUnqueued("antigua")

	legacy := h.asLegacy()
	h.intercept.Store(interceptor(func(w http.ResponseWriter, r *http.Request, serve http.HandlerFunc) {
		if r.Method == http.MethodPost {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		legacy(w, r, serve)
	}))
	if _, _, err := a.sync.AutoPull(context.Background()); err == nil {
		t.Fatal("la publicación rechazada debía dar error")
	}
	h.legacy()
	a.autoPull()
	b.syncNow()
	assertSamePCs(t, a, b)
}

func (pc *testPC) autoSync() service.SyncReport {
	pc.t.Helper()
	rep, skipped, err := pc.sync.AutoSync(context.Background())
	if err != nil || skipped {
		pc.t.Fatalf("AutoSync: skipped=%v, %v", skipped, err)
	}
	return rep
}

// TestAutoSyncConColaVacia: sin nada que subir, el timer debe traer lo ajeno y notar un hub reiniciado.
func TestAutoSyncConColaVacia(t *testing.T) {
	bothStores(t, func(t *testing.T, h *testHub) {
		a, b := newTestPC(t, h, twoPCStart), newTestPC(t, h, twoPCStart)
		a.save("de A")
		a.autoSync()
		b.save("de B")
		b.autoSync()
		if rep := a.autoSync(); rep.Pushed != 0 || rep.Pull.Applied != 1 {
			t.Errorf("A debía recibir la de B sin subir nada: %+v", rep)
		}
		assertSamePCs(t, a, b)

		h.wipe()
		assertFull(t, a.autoSync(), hubLost, 2)
		assertFull(t, a.autoSync(), "", 0)
	})
}

// TestAutoSyncConHubApagado: el fallo se informa, la cola se conserva y el siguiente intento la sube.
func TestAutoSyncConHubApagado(t *testing.T) {
	bothStores(t, func(t *testing.T, h *testHub) {
		a, b := newTestPC(t, h, twoPCStart), newTestPC(t, h, twoPCStart)
		a.autoSync()
		m := a.save("sin conexión")
		h.intercept.Store(interceptor(func(w http.ResponseWriter, _ *http.Request, _ http.HandlerFunc) {
			w.WriteHeader(http.StatusBadGateway)
		}))
		if _, _, err := a.sync.AutoSync(context.Background()); err == nil {
			t.Fatal("con el hub apagado debía dar error")
		}
		pending, err := a.syncRepo.PendingMemoryKeys(context.Background(), "remote")
		if err != nil || !pending[m.SyncID] {
			t.Fatalf("el cambio debía seguir en la cola: %v, %v", pending, err)
		}

		h.intercept.Store(interceptor(passthrough))
		a.autoSync()
		b.autoSync()
		assertSamePCs(t, a, b)
		if b.live(m.SyncID) == nil {
			t.Error("la memoria creada sin conexión no llegó a B")
		}
	})
}

// TestTomarLaRemotaTrasOtroCambioGanaEnLasDosPC: si lo local cambió después del choque, el hub tiene ese
// cambio, más nuevo; la versión elegida debe publicarse para que las PC no queden distintas.
func TestTomarLaRemotaTrasOtroCambioGanaEnLasDosPC(t *testing.T) {
	changes := map[string]func(a, b *testPC, id string){
		"B edita":        func(_, b *testPC, id string) { b.edit(id, "otra de B") },
		"las dos borran": func(a, b *testPC, id string) { a.delete(a.live(id).ID); b.delete(b.live(id).ID) },
	}
	for name, change := range changes {
		t.Run(name, func(t *testing.T) {
			bothStores(t, func(t *testing.T, h *testHub) {
				a, b := newTestPC(t, h, twoPCStart), newTestPC(t, h, twoPCStart)
				id := clash(t, a, b, func(id string) { b.edit(id, "versión de B") })
				a.clock.advance(5 * time.Hour)
				b.clock.advance(6 * time.Hour)
				change(a, b, id)
				a.syncNow()
				b.syncNow()
				a.syncNow()

				b.resolve(id, true)
				b.syncNow()
				a.syncNow()
				h.wipe()
				a.syncNow()
				b.syncNow()
				assertSamePCs(t, a, b)
				if got := a.live(id); got == nil || got.Content != "versión de A" {
					t.Errorf("la versión elegida debía quedar en A: %+v", got)
				}
			})
		})
	}
}

// TestSyncCompletoTrasActualizarNoPisaLoConservado: --full tampoco debe saltarse la protección.
func TestSyncCompletoTrasActualizarNoPisaLoConservado(t *testing.T) {
	h := newTestHub(t)
	a, b := newTestPC(t, h, twoPCStart), newTestPC(t, h, twoPCStart)
	id := clash(t, a, b, func(id string) { b.edit(id, "versión de B") })
	b.syncNow()
	if err := b.syncRepo.DeleteConflict(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	b.forgetHubID()

	rep, err := b.sync.Sync(context.Background(), service.SyncOptions{Full: true})
	if err != nil {
		t.Fatalf("Sync completo: %v", err)
	}
	if got := b.live(id); got == nil || got.Content != "versión de B" {
		t.Errorf("--full pisó la versión conservada: %+v", got)
	}
	if rep.Pull.Conflicts != 1 {
		t.Errorf("debía informar 1 choque: %+v", rep.Pull)
	}
}

func TestResolverUnConflictoInexistenteDaError(t *testing.T) {
	a := newTestPC(t, newTestHub(t), twoPCStart)
	if err := a.sync.ResolveConflict(context.Background(), "mem-inexistente", true); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("se esperaba ErrNotFound, fue %v", err)
	}
}

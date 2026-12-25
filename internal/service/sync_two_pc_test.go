package service_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/javierv-dev/kandel/internal/adapter/httpsync"
	"github.com/javierv-dev/kandel/internal/adapter/sqlite"
	"github.com/javierv-dev/kandel/internal/domain"
	"github.com/javierv-dev/kandel/internal/hub"
	"github.com/javierv-dev/kandel/internal/service"
)

const testHubToken = "token-de-prueba"

// testClock es un reloj manual por PC: permite fijar el orden de los cambios sin esperar.
type testClock struct{ now time.Time }

func (c *testClock) Now() time.Time          { return c.now }
func (c *testClock) advance(d time.Duration) { c.now = c.now.Add(d) }

// downEmbedder simula un embebedor caído: el sync no necesita vectores.
type downEmbedder struct{}

var errEmbedderDown = errors.New("embebedor caído")

func (downEmbedder) Embed(context.Context, string) ([]float32, error) { return nil, errEmbedderDown }
func (downEmbedder) EmbedQuery(context.Context, string) ([]float32, error) {
	return nil, errEmbedderDown
}
func (downEmbedder) EmbedBatch(context.Context, []string) ([][]float32, error) {
	return nil, errEmbedderDown
}
func (downEmbedder) Dimensions() int { return 3 }
func (downEmbedder) Model() string   { return "test" }

// testHub es un hub real por HTTP cuyo almacén se puede vaciar sin cambiar de URL.
type testHub struct {
	t       *testing.T
	url     string
	handler atomic.Value // http.Handler
}

func newTestHub(t *testing.T) *testHub {
	t.Helper()
	h := &testHub{t: t}
	h.wipe()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.handler.Load().(http.Handler).ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	h.url = srv.URL
	return h
}

// wipe cambia el almacén por uno vacío, como un hub que pierde su base al reiniciar.
func (h *testHub) wipe() {
	h.t.Helper()
	store, err := sqlite.OpenHubStore(context.Background(), filepath.Join(h.t.TempDir(), "hub.db"))
	if err != nil {
		h.t.Fatalf("OpenHubStore: %v", err)
	}
	h.t.Cleanup(func() { store.Close() })
	h.handler.Store(http.HandlerFunc(hub.Handler(store).ServeHTTP))
}

// testPC es una instalación completa: base SQLite real, servicio de memorias y sync por HTTP.
type testPC struct {
	t        *testing.T
	clock    *testClock
	uow      *sqlite.UnitOfWork
	repo     *sqlite.MemoryRepo
	syncRepo *sqlite.SyncRepo
	memories *service.MemoryService
	sync     *service.SyncService
}

func newTestPC(t *testing.T, h *testHub, now time.Time) *testPC {
	t.Helper()
	db, err := sqlite.Open(context.Background(), filepath.Join(t.TempDir(), "pc.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	pc := &testPC{
		t: t, clock: &testClock{now: now}, uow: sqlite.NewUnitOfWork(db),
		repo: sqlite.NewMemoryRepo(db), syncRepo: sqlite.NewSyncRepo(db),
	}
	pc.memories = service.NewMemoryService(pc.repo, pc.syncRepo, pc.uow, pc.clock, downEmbedder{}, sqlite.NewVectorIndex(db))
	pc.sync = service.NewSyncService(pc.syncRepo, httpsync.NewClient(h.url), pc.repo, pc.uow, testHubToken,
		service.WithSyncHubURL(h.url))
	return pc
}

func (pc *testPC) save(title string) domain.Memory {
	pc.t.Helper()
	res, err := pc.memories.Save(context.Background(), service.SaveInput{
		Project: "proj", Type: domain.TypeDiscovery, Scope: domain.ScopeProject,
		Title: title, Content: "contenido de " + title,
	})
	if err != nil {
		pc.t.Fatalf("Save %q: %v", title, err)
	}
	return res.Memory
}

func (pc *testPC) syncNow() service.SyncReport {
	pc.t.Helper()
	rep, err := pc.sync.Sync(context.Background(), service.SyncOptions{Push: true, Pull: true})
	if err != nil {
		pc.t.Fatalf("Sync: %v", err)
	}
	return rep
}

// live devuelve la memoria viva con ese sync_id, o nil si está borrada o no existe.
func (pc *testPC) live(syncID string) *domain.Memory {
	pc.t.Helper()
	m, err := pc.repo.GetBySyncID(context.Background(), syncID)
	if err != nil {
		pc.t.Fatalf("GetBySyncID: %v", err)
	}
	return m
}

func (pc *testPC) delete(id int64) {
	pc.t.Helper()
	if err := pc.memories.Delete(context.Background(), id); err != nil {
		pc.t.Fatalf("Delete: %v", err)
	}
}

func (pc *testPC) restore(id int64) {
	pc.t.Helper()
	if _, err := pc.memories.Restore(context.Background(), id); err != nil {
		pc.t.Fatalf("Restore: %v", err)
	}
}

var twoPCStart = time.Date(2026, 1, 10, 10, 0, 0, 0, time.UTC)

// TestRestauradaVuelveALasDosPC: el borrado ya publicado no debe ganarle a la restauración posterior.
// El caso de pausa 0 cubre el empate: las fechas se guardan con precisión de segundos.
func TestRestauradaVuelveALasDosPC(t *testing.T) {
	for _, pause := range []time.Duration{0, time.Hour} {
		t.Run(fmt.Sprintf("pausa %s", pause), func(t *testing.T) {
			h := newTestHub(t)
			a, b := newTestPC(t, h, twoPCStart), newTestPC(t, h, twoPCStart)
			m := a.save("restaurable")
			a.syncNow()
			b.syncNow()

			a.clock.advance(time.Hour)
			a.delete(m.ID)
			a.syncNow()
			b.syncNow()
			if b.live(m.SyncID) != nil {
				t.Fatal("el borrado debía llegar a la otra PC")
			}

			a.clock.advance(pause)
			a.restore(m.ID)
			a.syncNow()
			b.syncNow()
			if a.live(m.SyncID) == nil {
				t.Error("la PC que restauró volvió a perder la memoria")
			}
			if b.live(m.SyncID) == nil {
				t.Error("la restauración no llegó a la otra PC")
			}

			// Bajar todo desde 0 tampoco debe volver a borrarla.
			if _, err := a.sync.Sync(context.Background(), service.SyncOptions{Full: true}); err != nil {
				t.Fatalf("Sync completo: %v", err)
			}
			if a.live(m.SyncID) == nil {
				t.Error("una bajada completa volvió a borrar la memoria restaurada")
			}
		})
	}
}

// TestBorradoRemotoConservaSuFecha: B debe fechar el borrado cuando ocurrió en A, no cuando lo recibió.
// Con la hora de recepción, una restauración hecha entre ambos momentos parecería anterior al borrado.
func TestBorradoRemotoConservaSuFecha(t *testing.T) {
	h := newTestHub(t)
	a, b := newTestPC(t, h, twoPCStart), newTestPC(t, h, twoPCStart)
	m := a.save("borrada en A")
	a.syncNow()
	b.syncNow()

	a.clock.advance(time.Hour)
	deletedAt := a.clock.now
	a.delete(m.ID)
	a.syncNow()
	b.syncNow()

	got, err := b.repo.GetBySyncIDAny(context.Background(), m.SyncID)
	if err != nil || got == nil || got.DeletedAt == nil {
		t.Fatalf("la memoria debía quedar borrada en B: %+v, %v", got, err)
	}
	if !got.DeletedAt.Equal(deletedAt) {
		t.Errorf("fecha del borrado en B: %v, se esperaba %v", got.DeletedAt, deletedAt)
	}
}

// TestChoqueConColaLarga: una edición pendiente se detecta aunque tenga más de un lote por delante.
func TestChoqueConColaLarga(t *testing.T) {
	ctx := context.Background()
	h := newTestHub(t)
	a, b := newTestPC(t, h, twoPCStart), newTestPC(t, h, twoPCStart)
	m := a.save("compartida")
	a.syncNow()
	b.syncNow()

	err := b.uow.Do(ctx, func(ctx context.Context) error {
		for i := range 600 {
			if err := b.syncRepo.EnqueueMutation(ctx, domain.SyncMutation{
				TargetKey: "remote", Entity: domain.SyncEntitySession, EntityKey: fmt.Sprintf("s-%d", i),
				Op: domain.SyncOpUpsert, Payload: []byte("{}"), Source: "local",
			}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("llenar la cola: %v", err)
	}

	edit := func(pc *testPC, content string) {
		local := pc.live(m.SyncID)
		if _, err := pc.memories.Update(ctx, local.ID, service.UpdateInput{Content: &content}); err != nil {
			t.Fatalf("Update: %v", err)
		}
	}
	b.clock.advance(time.Hour)
	edit(b, "edición local en B")
	a.clock.advance(2 * time.Hour)
	edit(a, "edición más nueva en A")
	a.syncNow()

	res, err := b.sync.Pull(ctx)
	if err != nil {
		t.Fatalf("Pull: %v", err)
	}
	if res.Conflicts != 1 {
		t.Errorf("se esperaba 1 choque, hubo %d", res.Conflicts)
	}
	if got := b.live(m.SyncID); got.Content != "edición local en B" {
		t.Errorf("la edición pendiente de B se pisó sin avisar: %q", got.Content)
	}
}

package service_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/javierv-dev/kandel/internal/adapter/httpsync"
	"github.com/javierv-dev/kandel/internal/adapter/sqlite"
	"github.com/javierv-dev/kandel/internal/config"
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

// testHub es un hub real por HTTP cuyo almacén se puede vaciar sin cambiar de URL. mode elige el
// almacén: en disco (backup) o en RAM (relay), donde vaciarlo equivale a reiniciar el hub.
type testHub struct {
	t         *testing.T
	mode      string
	url       string
	path      string       // hub.db del almacén vigente tras el último wipe (vacío en relay)
	close     func() error // cierra ese hub.db
	handler   atomic.Value // http.HandlerFunc
	intercept atomic.Value // interceptor
	posts     atomic.Int32 // subidas recibidas
}

// interceptor deja que una prueba altere lo que el hub recibe o responde; serve atiende la petición.
type interceptor func(w http.ResponseWriter, r *http.Request, serve http.HandlerFunc)

func passthrough(w http.ResponseWriter, r *http.Request, serve http.HandlerFunc) { serve(w, r) }

// newTestHub es el hub en disco.
func newTestHub(t *testing.T) *testHub {
	t.Helper()
	return newHubInMode(t, config.HubModeBackup)
}

// bothStores corre la prueba contra los dos almacenes del hub.
func bothStores(t *testing.T, test func(t *testing.T, h *testHub)) {
	t.Helper()
	for _, mode := range []string{config.HubModeBackup, config.HubModeRelay} {
		t.Run(mode, func(t *testing.T) { test(t, newHubInMode(t, mode)) })
	}
}

func newHubInMode(t *testing.T, mode string) *testHub {
	t.Helper()
	h := &testHub{t: t, mode: mode}
	h.wipe()
	h.intercept.Store(interceptor(passthrough))
	serve := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.handler.Load().(http.HandlerFunc)(w, r)
	})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			h.posts.Add(1)
		}
		h.intercept.Load().(interceptor)(w, r, serve)
	}))
	t.Cleanup(srv.Close)
	h.url = srv.URL
	return h
}

// wipe cambia el almacén por uno vacío, como un hub que pierde su base al reiniciar.
func (h *testHub) wipe() {
	h.t.Helper()
	path, handler, closeStore := h.emptyStore()
	h.path, h.close = path, closeStore
	h.handler.Store(handler)
}

func (h *testHub) emptyStore() (string, http.HandlerFunc, func() error) {
	h.t.Helper()
	if h.mode == config.HubModeRelay {
		return "", hub.Handler(hub.NewMemoryStore(), hub.WithMode(h.mode)).ServeHTTP, nil
	}
	path := filepath.Join(h.t.TempDir(), "hub.db")
	handler, closeStore := h.openStore(path)
	return path, handler, closeStore
}

func (h *testHub) openStore(path string) (http.HandlerFunc, func() error) {
	h.t.Helper()
	store, err := sqlite.OpenHubStore(context.Background(), path)
	if err != nil {
		h.t.Fatalf("OpenHubStore: %v", err)
	}
	h.t.Cleanup(func() { store.Close() })
	return hub.Handler(store, hub.WithMode(h.mode)).ServeHTTP, store.Close
}

// restore detiene el hub, instala la copia como hace `kandel hub restore` y lo vuelve a arrancar.
func (h *testHub) restore(copyPath string) {
	h.t.Helper()
	if err := h.close(); err != nil {
		h.t.Fatalf("cerrar hub.db: %v", err)
	}
	if _, err := sqlite.RestoreHub(context.Background(), copyPath, h.path); err != nil {
		h.t.Fatalf("RestoreHub: %v", err)
	}
	handler, closeStore := h.openStore(h.path)
	h.close = closeStore
	h.handler.Store(handler)
}

// wipeBefore vacía el hub justo antes de la n-ésima petición con ese método: un reinicio a medias.
func (h *testHub) wipeBefore(method string, n int32) {
	h.t.Helper()
	_, fresh, _ := h.emptyStore()
	var seen atomic.Int32
	h.intercept.Store(interceptor(func(w http.ResponseWriter, r *http.Request, serve http.HandlerFunc) {
		if r.Method == method && seen.Add(1) == n {
			h.handler.Store(fresh)
		}
		serve(w, r)
	}))
}

// rollback borra las filas sin cambiar el hub_id, como un hub.db antiguo puesto a mano.
func (h *testHub) rollback() {
	h.t.Helper()
	db, err := sql.Open("sqlite", h.path)
	if err != nil {
		h.t.Fatalf("abrir hub.db: %v", err)
	}
	defer db.Close()
	if _, err := db.Exec(`DELETE FROM hub_changes`); err != nil {
		h.t.Fatalf("vaciar filas: %v", err)
	}
}

// legacy imita un hub anterior a hub_id: ignora el parámetro y no informa hub_id ni modo.
func (h *testHub) legacy() { h.intercept.Store(h.asLegacy()) }

func (h *testHub) asLegacy() interceptor {
	return func(w http.ResponseWriter, r *http.Request, serve http.HandlerFunc) {
		q := r.URL.Query()
		q.Del("hub_id")
		r.URL.RawQuery = q.Encode()
		rec := httptest.NewRecorder()
		serve(rec, r)
		var body map[string]json.RawMessage
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			h.t.Errorf("respuesta del hub: %v", err)
		}
		delete(body, "hub_id")
		delete(body, "mode")
		w.WriteHeader(rec.Code)
		_ = json.NewEncoder(w).Encode(body)
	}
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
	pc.sync.SetNow(pc.clock.Now)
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
			bothStores(t, func(t *testing.T, h *testHub) { testRestaurada(t, h, pause) })
		})
	}
}

func testRestaurada(t *testing.T, h *testHub, pause time.Duration) {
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
}

// TestBorradoRemotoConservaSuFecha: B debe fechar el borrado cuando ocurrió en A, no cuando lo recibió.
// Con la hora de recepción, una restauración hecha entre ambos momentos parecería anterior al borrado.
func TestBorradoRemotoConservaSuFecha(t *testing.T) {
	bothStores(t, testBorradoRemotoConservaSuFecha)
}

func testBorradoRemotoConservaSuFecha(t *testing.T, h *testHub) {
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
	bothStores(t, testChoqueConColaLarga)
}

func testChoqueConColaLarga(t *testing.T, h *testHub) {
	ctx := context.Background()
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

// snapshot devuelve las memorias vivas por sync_id. Comparar dos fotos detecta a la vez filas que
// faltan, contenido distinto y borrados que no llegaron.
func (pc *testPC) snapshot() map[string]string {
	pc.t.Helper()
	out := map[string]string{}
	after := ""
	for {
		page, err := pc.repo.ListForSync(context.Background(), after, 500)
		if err != nil {
			pc.t.Fatalf("ListForSync: %v", err)
		}
		if len(page) == 0 {
			return out
		}
		for _, m := range page {
			after = m.SyncID
			if !m.IsDeleted() {
				out[m.SyncID] = m.Title + " | " + m.Content
			}
		}
	}
}

func assertSamePCs(t *testing.T, a, b *testPC) {
	t.Helper()
	left, right := a.snapshot(), b.snapshot()
	for id, got := range left {
		if right[id] != got {
			t.Errorf("A tiene %q (%s) y B tiene %q", got, id, right[id])
		}
	}
	for id, got := range right {
		if _, ok := left[id]; !ok {
			t.Errorf("B tiene %q (%s) y A no", got, id)
		}
	}
}

// insertUnqueued guarda una memoria sin encolarla, como las anteriores a la cola o ya purgadas.
func (pc *testPC) insertUnqueued(syncID string) {
	pc.t.Helper()
	if _, err := pc.repo.Add(context.Background(), domain.Memory{
		SyncID: syncID, Project: "proj", Type: domain.TypeDiscovery, Scope: domain.ScopeProject,
		Title: syncID, Content: "contenido de " + syncID, CreatedAt: pc.clock.now, UpdatedAt: pc.clock.now,
	}); err != nil {
		pc.t.Fatalf("Add %q: %v", syncID, err)
	}
}

// TestHubVaciadoYRepobladoNoPasaInadvertido (P1): si otra PC republica antes, el cursor viejo ya no
// supera al del hub; sin identificador se perdían filas sin aviso.
func TestHubVaciadoYRepobladoNoPasaInadvertido(t *testing.T) {
	bothStores(t, testHubVaciadoYRepobladoNoPasaInadvertido)
}

func testHubVaciadoYRepobladoNoPasaInadvertido(t *testing.T, h *testHub) {
	a, b := newTestPC(t, h, twoPCStart), newTestPC(t, h, twoPCStart)
	a.save("primera de A")
	a.save("segunda de A")
	a.syncNow() // A queda con cursor 2

	h.wipe()
	for _, title := range []string{"primera de B", "segunda de B", "tercera de B"} {
		b.save(title)
	}
	b.syncNow()

	rep := a.syncNow()
	if rep.Pull.Applied != 3 {
		t.Errorf("A debía recibir las 3 memorias de B, recibió %d", rep.Pull.Applied)
	}
	b.syncNow()
	assertSamePCs(t, a, b)
}

// TestAutoPullPrevioNoImpidePublicarLasAntiguas (P2): el AutoPull mueve el cursor, así que "cursor 0"
// ya no sirve para saber si falta la primera publicación.
func TestAutoPullPrevioNoImpidePublicarLasAntiguas(t *testing.T) {
	bothStores(t, testAutoPullPrevioNoImpidePublicarLasAntiguas)
}

func testAutoPullPrevioNoImpidePublicarLasAntiguas(t *testing.T, h *testHub) {
	ctx := context.Background()
	a, b := newTestPC(t, h, twoPCStart), newTestPC(t, h, twoPCStart)
	b.save("ya publicada por B")
	b.syncNow()
	a.insertUnqueued("antigua-1")
	a.insertUnqueued("antigua-2")

	if _, _, err := a.sync.AutoPull(ctx); err != nil {
		t.Fatalf("AutoPull: %v", err)
	}
	a.syncNow()
	b.syncNow()
	assertSamePCs(t, a, b)
}

// forgetHubID deja el cursor como lo tenía una base v10: sin hub_id ni marca de publicado.
func (pc *testPC) forgetHubID() {
	pc.t.Helper()
	ctx, key := context.Background(), pc.sync.CursorKey()
	state, err := pc.syncRepo.GetCursor(ctx, key)
	if err != nil || state.Cursor == 0 {
		pc.t.Fatalf("hacía falta un cursor mayor que 0: %+v, %v", state, err)
	}
	if err := pc.syncRepo.SetCursor(ctx, key, state.Cursor, ""); err != nil {
		pc.t.Fatalf("SetCursor: %v", err)
	}
	if err := pc.syncRepo.SetPublishedHubID(ctx, key, ""); err != nil {
		pc.t.Fatalf("SetPublishedHubID: %v", err)
	}
}

func assertFull(t *testing.T, rep service.SyncReport, reason string, pushed int) {
	t.Helper()
	if rep.FullReason != reason || rep.FullPushed != pushed {
		t.Errorf("reposición: %q con %d, se esperaba %q con %d", rep.FullReason, rep.FullPushed, reason, pushed)
	}
}

const (
	firstSync = "primer sync con este hub"
	hubLost   = "el hub perdió su historial"
)

// manyRows supera la página de bajada y el lote de subida (500).
const manyRows = 600

// TestSegundoSyncSinCambiosNoRepublica incluye una PC sin memorias: no viaja ningún lote y aun así el
// hub debe quedar dado por publicado con el hub_id que informó la bajada.
func TestSegundoSyncSinCambiosNoRepublica(t *testing.T) {
	bothStores(t, testSegundoSyncSinCambiosNoRepublica)
}

func testSegundoSyncSinCambiosNoRepublica(t *testing.T, h *testHub) {
	ctx := context.Background()
	empty := newTestPC(t, h, twoPCStart)
	assertFull(t, empty.syncNow(), firstSync, 0)
	assertFull(t, empty.syncNow(), "", 0)

	a := newTestPC(t, h, twoPCStart)
	a.save("única")
	a.syncNow()
	posts := h.posts.Load()
	assertFull(t, a.syncNow(), "", 0)
	if _, _, err := a.sync.AutoPull(ctx); err != nil {
		t.Fatalf("AutoPull: %v", err)
	}
	if got := h.posts.Load(); got != posts {
		t.Errorf("sin cambios no debía subir nada: %d subida(s) de más", got-posts)
	}
}

// TestHubReiniciadoEntrePaginasDeBajada: un sync de solo bajada ve el cambio de hub y no publica; la
// siguiente sincronización completa debe hacerlo.
func TestHubReiniciadoEntrePaginasDeBajada(t *testing.T) {
	bothStores(t, testHubReiniciadoEntrePaginasDeBajada)
}

func testHubReiniciadoEntrePaginasDeBajada(t *testing.T, h *testHub) {
	ctx := context.Background()
	a, b := newTestPC(t, h, twoPCStart), newTestPC(t, h, twoPCStart)
	b.save("propia de B")
	b.syncNow()
	for i := range manyRows {
		a.insertUnqueued(fmt.Sprintf("a-%03d", i))
	}
	a.syncNow()

	h.wipeBefore(http.MethodGet, 2)
	rep, err := b.sync.Sync(ctx, service.SyncOptions{Pull: true})
	if err != nil {
		t.Fatalf("Sync de bajada: %v", err)
	}
	if !rep.Pull.HubReset {
		t.Errorf("el cambio de hub entre páginas debía informarse: %+v", rep.Pull)
	}
	assertFull(t, rep, "", 0)

	assertFull(t, b.syncNow(), hubLost, 501) // la primera página y la propia
	a.syncNow()
	b.syncNow()
	assertSamePCs(t, a, b)
	if got := len(b.snapshot()); got != manyRows+1 {
		t.Errorf("B debía acabar con %d memorias, tiene %d", manyRows+1, got)
	}
}

// TestHubReiniciadoEntreLotesDePublicacion: con los lotes repartidos entre dos hubs no se puede dar
// nada por publicado.
func TestHubReiniciadoEntreLotesDePublicacion(t *testing.T) {
	bothStores(t, testHubReiniciadoEntreLotesDePublicacion)
}

func testHubReiniciadoEntreLotesDePublicacion(t *testing.T, h *testHub) {
	a, b := newTestPC(t, h, twoPCStart), newTestPC(t, h, twoPCStart)
	for i := range manyRows {
		a.insertUnqueued(fmt.Sprintf("a-%03d", i))
	}

	h.wipeBefore(http.MethodPost, 2)
	assertFull(t, a.syncNow(), firstSync, manyRows)
	assertFull(t, a.syncNow(), firstSync, manyRows)
	assertFull(t, a.syncNow(), "", 0)

	b.syncNow()
	assertSamePCs(t, a, b)
}

func TestClienteNuevoConHubAntiguo(t *testing.T) {
	h := newTestHub(t)
	h.legacy()
	a, b := newTestPC(t, h, twoPCStart), newTestPC(t, h, twoPCStart)
	a.insertUnqueued("antigua")

	rep := a.syncNow()
	assertFull(t, rep, firstSync, 1)
	if rep.Pull.HubID != "" {
		t.Fatalf("el hub de la prueba no debía identificarse: %q", rep.Pull.HubID)
	}
	b.save("de B")
	b.syncNow()
	assertFull(t, a.syncNow(), "", 0)
	assertSamePCs(t, a, b)

	h.wipe()
	rep = a.syncNow()
	assertFull(t, rep, hubLost, 2)
	if !rep.Pull.HubReset {
		t.Errorf("el cursor por delante debía detectarse: %+v", rep.Pull)
	}
}

// TestClienteActualizadoBajaDesdeCero: un cursor de v10 no dice de qué hub es. Si el hub cambió, seguir
// desde él perdería filas; y bajar de nuevo no significa que el hub perdiera su historial.
func TestClienteActualizadoBajaDesdeCero(t *testing.T) {
	bothStores(t, testClienteActualizadoBajaDesdeCero)
}

func testClienteActualizadoBajaDesdeCero(t *testing.T, h *testHub) {
	ctx := context.Background()
	a, b := newTestPC(t, h, twoPCStart), newTestPC(t, h, twoPCStart)
	a.save("primera de A")
	a.save("segunda de A")
	a.syncNow()
	a.forgetHubID()

	rep := a.syncNow() // mismo hub
	assertFull(t, rep, firstSync, 2)
	if rep.Pull.HubReset || rep.Pull.Applied != 0 {
		t.Errorf("volver a bajar es idempotente y no es una pérdida: %+v", rep.Pull)
	}

	a.forgetHubID()
	h.wipe()
	for _, title := range []string{"primera de B", "segunda de B", "tercera de B"} {
		b.save(title)
	}
	b.syncNow()

	pull, _, err := a.sync.AutoPull(ctx)
	if err != nil {
		t.Fatalf("AutoPull: %v", err)
	}
	if pull.HubReset || pull.Applied != 3 {
		t.Errorf("debía recibir las 3 sin informar pérdida: %+v", pull)
	}
	b.syncNow()
	assertSamePCs(t, a, b)
}

// TestHubRetrocedidoConElMismoIDSeRepone: el identificador no cambia, así que solo el cursor lo delata.
// Vale aunque lo note un sync de solo bajada.
func TestHubRetrocedidoConElMismoIDSeRepone(t *testing.T) {
	h := newTestHub(t)
	a := newTestPC(t, h, twoPCStart)
	a.insertUnqueued("antigua")
	a.syncNow()

	h.rollback()
	rep, err := a.sync.Sync(context.Background(), service.SyncOptions{Pull: true})
	if err != nil {
		t.Fatalf("Sync de bajada: %v", err)
	}
	if !rep.Pull.HubReset {
		t.Fatalf("el retroceso debía detectarse: %+v", rep.Pull)
	}
	assertFull(t, a.syncNow(), firstSync, 1)
}

// TestSyncCompletoInterrumpidoSeRepite: --full falla al publicar y el siguiente sync normal lo termina.
func TestSyncCompletoInterrumpidoSeRepite(t *testing.T) {
	bothStores(t, testSyncCompletoInterrumpidoSeRepite)
}

func testSyncCompletoInterrumpidoSeRepite(t *testing.T, h *testHub) {
	a := newTestPC(t, h, twoPCStart)
	a.insertUnqueued("antigua")
	a.syncNow()

	h.intercept.Store(interceptor(func(w http.ResponseWriter, r *http.Request, serve http.HandlerFunc) {
		if r.Method == http.MethodPost {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		serve(w, r)
	}))
	if _, err := a.sync.Sync(context.Background(), service.SyncOptions{Full: true}); err == nil {
		t.Fatal("la subida rechazada debía dar error")
	}
	h.intercept.Store(interceptor(passthrough))
	assertFull(t, a.syncNow(), firstSync, 1)
}

// TestHubAntiguoReintentaLaPublicacionFallida: sin hub_id la única señal de reintento es el cursor 0, y
// la bajada previa a publicar no debe borrarla.
func TestHubAntiguoReintentaLaPublicacionFallida(t *testing.T) {
	h := newTestHub(t)
	h.legacy()
	a, b := newTestPC(t, h, twoPCStart), newTestPC(t, h, twoPCStart)
	b.save("ya publicada por B")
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
	if _, err := a.sync.Sync(context.Background(), service.SyncOptions{Push: true, Pull: true}); err == nil {
		t.Fatal("la subida rechazada debía dar error")
	}
	h.legacy()
	assertFull(t, a.syncNow(), firstSync, 2)
	b.syncNow()
	assertSamePCs(t, a, b)
}

// TestReiniciarElHubRelayNoPierdeMemorias: con el hub apagado cada PC sigue trabajando; al volver vacío,
// las dos republican y ni se pierde nada ni revive lo borrado.
func TestReiniciarElHubRelayNoPierdeMemorias(t *testing.T) {
	ctx := context.Background()
	h := newHubInMode(t, config.HubModeRelay)
	a, b := newTestPC(t, h, twoPCStart), newTestPC(t, h, twoPCStart)
	a.save("intacta")
	doomed := a.save("se borra en A")
	edited := a.save("se edita en B")
	a.syncNow()
	b.syncNow()

	a.clock.advance(time.Hour)
	a.delete(doomed.ID)
	a.save("nueva de A")
	b.clock.advance(time.Hour)
	content := "editada con el hub apagado"
	if _, err := b.memories.Update(ctx, b.live(edited.SyncID).ID, service.UpdateInput{Content: &content}); err != nil {
		t.Fatalf("Update: %v", err)
	}
	b.save("nueva de B")
	h.wipe()

	// B va primero y todavía tiene viva la memoria que A borró.
	if rep := b.syncNow(); rep.FullReason != hubLost {
		t.Errorf("B debía notar el reinicio: %+v", rep)
	}
	if rep := a.syncNow(); rep.FullReason != hubLost {
		t.Errorf("A debía notar el reinicio: %+v", rep)
	}
	b.syncNow()

	// Una PC nueva solo puede recibir lo que el hub tiene: comprueba que quedó completo.
	c := newTestPC(t, h, twoPCStart)
	c.syncNow()
	assertSamePCs(t, a, b)
	assertSamePCs(t, a, c)
	if got := len(a.snapshot()); got != 4 {
		t.Errorf("se esperaban 4 memorias vivas, hay %d: %v", got, a.snapshot())
	}
	if a.live(doomed.SyncID) != nil || b.live(doomed.SyncID) != nil {
		t.Error("la memoria borrada revivió")
	}
	if got := b.live(edited.SyncID); got == nil || got.Content != content {
		t.Errorf("se perdió la edición hecha con el hub apagado: %+v", got)
	}
}

func TestStatusInformaModoYPublicado(t *testing.T) {
	bothStores(t, func(t *testing.T, h *testHub) {
		a := newTestPC(t, h, twoPCStart)
		status := func() service.SyncStatus {
			t.Helper()
			st, err := a.sync.Status(context.Background())
			if err != nil || st.HubErr != nil {
				t.Fatalf("Status: %v, %v", err, st.HubErr)
			}
			if st.HubMode != h.mode {
				t.Errorf("modo %q, se esperaba %q", st.HubMode, h.mode)
			}
			return st
		}
		if st := status(); st.HubID != "" || st.PublishedHubID != "" {
			t.Errorf("sin sincronizar no hay nada recordado: %+v", st)
		}
		a.save("única")
		a.syncNow()
		if st := status(); st.HubID == "" || st.PublishedHubID != st.HubID {
			t.Errorf("tras sincronizar debía constar como publicado: %+v", st)
		}
	})
}

// TestCopiaAntiguaRestauradaSeRepone: tras `kandel hub restore` las PC vuelven a publicar lo que la
// copia no tenía, incluidos los borrados, y el hub queda completo para una PC nueva.
func TestCopiaAntiguaRestauradaSeRepone(t *testing.T) {
	for _, first := range []string{"sincroniza primero A", "sincroniza primero B"} {
		t.Run(first, func(t *testing.T) { testCopiaRestaurada(t, first == "sincroniza primero B") })
	}
}

func testCopiaRestaurada(t *testing.T, bFirst bool) {
	ctx := context.Background()
	h := newTestHub(t)
	a, b := newTestPC(t, h, twoPCStart), newTestPC(t, h, twoPCStart)
	edited := a.save("para editar")
	removed := a.save("para borrar")
	b.save("antigua de B")
	a.syncNow()
	b.syncNow()
	a.syncNow()

	copyPath := filepath.Join(t.TempDir(), "copia.db")
	if err := sqlite.BackupHub(ctx, h.path, copyPath); err != nil {
		t.Fatalf("BackupHub con el hub en marcha: %v", err)
	}

	a.clock.advance(time.Hour)
	b.clock.advance(time.Hour)
	a.save("posterior de A")
	b.save("posterior de B")
	content := "editada después de la copia"
	if _, err := a.memories.Update(ctx, edited.ID, service.UpdateInput{Content: &content}); err != nil {
		t.Fatalf("Update: %v", err)
	}
	a.delete(removed.ID)
	a.syncNow()
	b.syncNow()
	a.syncNow()
	assertSamePCs(t, a, b)
	want := a.snapshot()

	h.restore(copyPath)
	one, other := a, b
	if bFirst {
		one, other = b, a
	}
	if rep := one.syncNow(); rep.FullReason != hubLost {
		t.Errorf("debía notar el hub restaurado: %q", rep.FullReason)
	}
	other.syncNow()
	one.syncNow()

	assertSamePCs(t, a, b)
	fresh := newTestPC(t, h, twoPCStart)
	fresh.syncNow()
	assertSamePCs(t, a, fresh)
	if got := a.snapshot(); !maps.Equal(got, want) {
		t.Errorf("las PC cambiaron al restaurar: %v, se esperaba %v", got, want)
	}
	for name, pc := range map[string]*testPC{"A": a, "B": b, "nueva": fresh} {
		if pc.live(removed.SyncID) != nil {
			t.Errorf("en %s reapareció la memoria borrada", name)
		}
	}
}

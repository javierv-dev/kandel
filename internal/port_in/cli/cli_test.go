package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/javierv-dev/kandel/internal/diagnostic"
	"github.com/javierv-dev/kandel/internal/domain"
	"github.com/javierv-dev/kandel/internal/ports"
	"github.com/javierv-dev/kandel/internal/service"
)

// fakeMemory registra las llamadas recibidas para comprobar que la CLI traduce flags y
// argumentos al caso de uso correcto, sin tocar SQL ni Ollama.
type fakeMemory struct {
	saveInput   service.SaveInput
	searchQuery ports.SearchQuery
	recentQuery ports.RecentQuery
	deletedID   int64
	restoredID  int64
	getID       int64
	getResult   *domain.Memory
	saveErr     error
	projects    []string
}

func (f *fakeMemory) Save(_ context.Context, in service.SaveInput) (service.SaveResult, error) {
	f.saveInput = in
	if f.saveErr != nil {
		return service.SaveResult{}, f.saveErr
	}
	return service.SaveResult{Memory: domain.Memory{ID: 7, Title: in.Title}, Outcome: service.SaveCreated}, nil
}

func (f *fakeMemory) Get(_ context.Context, id int64) (*domain.Memory, error) {
	f.getID = id
	return f.getResult, nil
}

func (f *fakeMemory) Recent(_ context.Context, q ports.RecentQuery) ([]domain.Memory, error) {
	f.recentQuery = q
	return nil, nil
}

func (f *fakeMemory) Search(_ context.Context, q ports.SearchQuery) ([]domain.SearchResult, error) {
	f.searchQuery = q
	return nil, nil
}

func (f *fakeMemory) Update(_ context.Context, _ int64, _ service.UpdateInput) (domain.Memory, error) {
	return domain.Memory{}, nil
}

func (f *fakeMemory) Delete(_ context.Context, id int64) error {
	f.deletedID = id
	return nil
}

func (f *fakeMemory) Restore(_ context.Context, id int64) (domain.Memory, error) {
	f.restoredID = id
	return domain.Memory{ID: id}, nil
}

func (f *fakeMemory) Projects(_ context.Context) ([]string, error) {
	return f.projects, nil
}

// fakeLifecycle registra las llamadas de ciclo de vida.
type fakeLifecycle struct{}

func (f *fakeLifecycle) PendingResolution(_ context.Context, _ string, _ int) ([]domain.Memory, error) {
	return nil, nil
}

// fakeEmbedding registra las llamadas de mantenimiento de vectores.
type fakeEmbedding struct {
	backfillCalled bool
	warmupCalled   bool
	reembedID      int64
	backfillResult service.BackfillResult
}

func (f *fakeEmbedding) Backfill(context.Context) (service.BackfillResult, error) {
	f.backfillCalled = true
	return f.backfillResult, nil
}
func (f *fakeEmbedding) SweepBackfill(context.Context) (service.BackfillResult, bool, error) {
	f.backfillCalled = true
	return f.backfillResult, false, nil
}
func (f *fakeEmbedding) Warmup(context.Context) error {
	f.warmupCalled = true
	return nil
}
func (f *fakeEmbedding) Reembed(_ context.Context, id int64) error {
	f.reembedID = id
	return nil
}

// fakeDoctor devuelve un reporte preprogramado.
type fakeDoctor struct {
	report diagnostic.Report
}

func (f fakeDoctor) Run(context.Context) diagnostic.Report { return f.report }

// fakeConflict registra las llamadas de conflictos.
type fakeConflict struct {
	candidates []service.Candidate
	findID     int64
}

func (f *fakeConflict) FindCandidates(_ context.Context, id int64, _ int) ([]service.Candidate, error) {
	f.findID = id
	return f.candidates, nil
}
func (f *fakeConflict) Compare(_ context.Context, _, _ int64) (domain.MemoryRelation, error) {
	return domain.MemoryRelation{}, nil
}
func (f *fakeConflict) RecordVerdict(_ context.Context, _, _ int64, _ domain.Verdict) (domain.MemoryRelation, error) {
	return domain.MemoryRelation{}, nil
}

// fakeSync registra las llamadas de sincronización.
type fakeSync struct {
	autoErr            error // error que devuelve AutoSync
	pushResult         service.PushResult
	pullResult         service.PullResult
	conflicts          []domain.SyncConflict
	pushed             bool
	pulled             bool
	resolvedID         string
	resolvedTakeRemote bool
	lastOpts           service.SyncOptions
	status             service.SyncStatus
}

func (f *fakeSync) Push(context.Context) (service.PushResult, error) {
	f.pushed = true
	return f.pushResult, nil
}
func (f *fakeSync) Pull(context.Context) (service.PullResult, error) {
	f.pulled = true
	return f.pullResult, nil
}
func (f *fakeSync) Sync(ctx context.Context, opts service.SyncOptions) (service.SyncReport, error) {
	f.lastOpts = opts
	var rep service.SyncReport
	if opts.Push || opts.Full {
		res, _ := f.Push(ctx)
		rep.Pushed = res.Count
	}
	if opts.Pull || opts.Full {
		rep.Pull, _ = f.Pull(ctx)
	}
	return rep, nil
}
func (f *fakeSync) Status(context.Context) (service.SyncStatus, error) {
	return f.status, nil
}
func (f *fakeSync) AutoPush(context.Context) (service.PushResult, bool, error) {
	f.pushed = true
	return f.pushResult, false, nil
}
func (f *fakeSync) AutoPull(context.Context) (service.PullResult, bool, error) {
	f.pulled = true
	return f.pullResult, false, nil
}
func (f *fakeSync) AutoSync(ctx context.Context) (service.SyncReport, bool, error) {
	if f.autoErr != nil {
		return service.SyncReport{}, false, f.autoErr
	}
	rep, err := f.Sync(ctx, service.SyncOptions{Push: true, Pull: true})
	return rep, false, err
}
func (f *fakeSync) ListConflicts(context.Context) ([]domain.SyncConflict, error) {
	return f.conflicts, nil
}
func (f *fakeSync) ResolveConflict(_ context.Context, syncID string, takeRemote bool) error {
	f.resolvedID = syncID
	f.resolvedTakeRemote = takeRemote
	return nil
}

// fakeSeed registra las llamadas del seed para comprobar el flujo del comando.
type fakeSeed struct {
	candidates   []service.SeedCandidate
	genInput     service.SeedGenerateInput
	genErr       error
	saved        []service.SeedCandidate
	savedProject string
	saveResult   service.SeedSaveResult
}

func (f *fakeSeed) Generate(_ context.Context, in service.SeedGenerateInput) ([]service.SeedCandidate, error) {
	f.genInput = in
	return f.candidates, f.genErr
}

func (f *fakeSeed) Save(_ context.Context, c []service.SeedCandidate, project string) (service.SeedSaveResult, error) {
	f.saved = c
	f.savedProject = project
	return f.saveResult, nil
}

// newTestApp construye un App con dobles y buffers de salida capturables.
func newTestApp() (*App, *fakeMemory, *fakeLifecycle, *bytes.Buffer, *bytes.Buffer) {
	mem := &fakeMemory{}
	life := &fakeLifecycle{}
	out := &bytes.Buffer{}
	errBuf := &bytes.Buffer{}
	app := &App{Memory: mem, Lifecycle: life, Embedding: &fakeEmbedding{}, Doctor: fakeDoctor{}, Conflict: &fakeConflict{}, Sync: &fakeSync{}, Out: out, Err: errBuf, Version: "test"}
	return app, mem, life, out, errBuf
}

func TestDispatchUnknownCommand(t *testing.T) {
	app, _, _, _, errBuf := newTestApp()
	err := Dispatch(context.Background(), []string{"frobnicate"}, app)
	if err == nil {
		t.Fatal("se esperaba error por comando desconocido")
	}
	if !strings.Contains(errBuf.String(), "comando desconocido") {
		t.Fatalf("stderr no menciona el comando desconocido: %q", errBuf.String())
	}
}

func TestDispatchVersion(t *testing.T) {
	app, _, _, out, _ := newTestApp()
	if err := Dispatch(context.Background(), []string{"version"}, app); err != nil {
		t.Fatalf("version devolvió error: %v", err)
	}
	got := out.String()
	if !strings.Contains(got, "kandel test") {
		t.Fatalf("salida de version inesperada: %q", got)
	}
	// Metadatos de build (§21 Eje 5): commit/fecha sin inyectar => "desconocido"; schema presente.
	for _, want := range []string{"commit:  desconocido", "built:   desconocido", "schema:  0"} {
		if !strings.Contains(got, want) {
			t.Fatalf("la salida de version no contiene %q: %q", want, got)
		}
	}
}

func TestDispatchHelpListsRegisteredCommands(t *testing.T) {
	app, _, _, out, _ := newTestApp()
	if err := Dispatch(context.Background(), nil, app); err != nil {
		t.Fatalf("ayuda devolvió error: %v", err)
	}
	for _, name := range []string{"session", "embeddings", "doctor", "sync", "seed", "tui"} {
		if !strings.Contains(out.String(), name) {
			t.Errorf("la ayuda no lista el comando %q:\n%s", name, out.String())
		}
	}
}

func TestEmbeddingsBackfill(t *testing.T) {
	app, _, _, _, _ := newTestApp()
	emb := &fakeEmbedding{backfillResult: service.BackfillResult{Embedded: 3}}
	app.Embedding = emb
	if err := Dispatch(context.Background(), []string{"embeddings", "backfill"}, app); err != nil {
		t.Fatalf("embeddings backfill devolvió error: %v", err)
	}
	if !emb.backfillCalled {
		t.Error("no se llamó a Backfill")
	}
}

func TestEmbeddingsReembedParsesID(t *testing.T) {
	app, _, _, _, _ := newTestApp()
	emb := &fakeEmbedding{}
	app.Embedding = emb
	if err := Dispatch(context.Background(), []string{"embeddings", "reembed", "8"}, app); err != nil {
		t.Fatalf("embeddings reembed devolvió error: %v", err)
	}
	if emb.reembedID != 8 {
		t.Errorf("reembedID = %d, se esperaba 8", emb.reembedID)
	}
}

func TestEmbeddingsUnknownSubcommand(t *testing.T) {
	app, _, _, _, _ := newTestApp()
	if err := Dispatch(context.Background(), []string{"embeddings", "frobnicate"}, app); err == nil {
		t.Fatal("se esperaba error por subcomando desconocido")
	}
}

func TestDoctorHealthy(t *testing.T) {
	app, _, _, out, _ := newTestApp()
	app.Doctor = fakeDoctor{report: diagnostic.Report{Worst: diagnostic.SeverityInfo}}
	if err := Dispatch(context.Background(), []string{"doctor"}, app); err != nil {
		t.Fatalf("doctor sano devolvió error: %v", err)
	}
	if !strings.Contains(out.String(), "Todo en orden") {
		t.Errorf("salida inesperada: %q", out.String())
	}
}

func TestDoctorErrorFails(t *testing.T) {
	app, _, _, _, _ := newTestApp()
	app.Doctor = fakeDoctor{report: diagnostic.Report{
		Worst:    diagnostic.SeverityError,
		Findings: []diagnostic.Finding{{Check: "x", Severity: diagnostic.SeverityError, Message: "roto"}},
	}}
	if err := Dispatch(context.Background(), []string{"doctor"}, app); err == nil {
		t.Fatal("doctor con error debe devolver error")
	}
}

func TestDoctorWarningDoesNotFail(t *testing.T) {
	app, _, _, _, _ := newTestApp()
	app.Doctor = fakeDoctor{report: diagnostic.Report{
		Worst:    diagnostic.SeverityWarning,
		Findings: []diagnostic.Finding{{Check: "x", Severity: diagnostic.SeverityWarning, Message: "ojo"}},
	}}
	if err := Dispatch(context.Background(), []string{"doctor"}, app); err != nil {
		t.Fatalf("un warning no debe hacer fallar doctor: %v", err)
	}
}

func TestSyncPushAndPull(t *testing.T) {
	t.Setenv("KANDEL_SYNC_URL", "http://localhost:8766")
	t.Setenv("KANDEL_SYNC_TOKEN", "tok")
	app, _, _, out, _ := newTestApp()
	sync := &fakeSync{pushResult: service.PushResult{Count: 2}, pullResult: service.PullResult{Applied: 3}}
	app.Sync = sync
	if err := Dispatch(context.Background(), []string{"sync"}, app); err != nil {
		t.Fatalf("sync devolvió error: %v", err)
	}
	if !sync.pushed || !sync.pulled {
		t.Error("sync debe hacer push y pull")
	}
	if !strings.Contains(out.String(), "2 subida") || !strings.Contains(out.String(), "3 bajada") {
		t.Errorf("debe informar subidas y bajadas: %q", out.String())
	}
}

func TestSyncOnlyPush(t *testing.T) {
	t.Setenv("KANDEL_SYNC_URL", "http://localhost:8766")
	t.Setenv("KANDEL_SYNC_TOKEN", "tok")
	app, _, _, _, _ := newTestApp()
	sync := &fakeSync{pushResult: service.PushResult{Count: 1}}
	app.Sync = sync
	if err := Dispatch(context.Background(), []string{"sync", "--push"}, app); err != nil {
		t.Fatalf("sync --push devolvió error: %v", err)
	}
	if !sync.pushed || sync.pulled {
		t.Error("sync --push debe subir, no bajar")
	}
}

func TestSyncConflictsList(t *testing.T) {
	app, _, _, out, _ := newTestApp()
	sync := &fakeSync{conflicts: []domain.SyncConflict{
		{SyncID: "j1", Project: "proj", IncomingOp: domain.SyncOpUpsert, Incoming: []byte(`{"title":"cerrada"}`)},
	}}
	app.Sync = sync
	if err := Dispatch(context.Background(), []string{"sync", "conflicts"}, app); err != nil {
		t.Fatalf("sync conflicts devolvió error: %v", err)
	}
	if sync.pushed || sync.pulled {
		t.Error("listar conflictos no debe tocar el hub")
	}
	s := out.String()
	if !strings.Contains(s, "j1") || !strings.Contains(s, "cerrada") {
		t.Errorf("debe listar el conflicto con su título remoto: %q", s)
	}
}

func TestSyncConflictsResolveTake(t *testing.T) {
	app, _, _, _, _ := newTestApp()
	sync := &fakeSync{}
	app.Sync = sync
	if err := Dispatch(context.Background(), []string{"sync", "conflicts", "--take", "j1"}, app); err != nil {
		t.Fatalf("sync conflicts --take devolvió error: %v", err)
	}
	if sync.resolvedID != "j1" || !sync.resolvedTakeRemote {
		t.Errorf("--take debe resolver j1 tomando la remota: id=%q take=%v", sync.resolvedID, sync.resolvedTakeRemote)
	}
}

func TestSyncConflictsResolveKeep(t *testing.T) {
	app, _, _, _, _ := newTestApp()
	sync := &fakeSync{}
	app.Sync = sync
	if err := Dispatch(context.Background(), []string{"sync", "conflicts", "--keep", "j1"}, app); err != nil {
		t.Fatalf("sync conflicts --keep devolvió error: %v", err)
	}
	if sync.resolvedID != "j1" || sync.resolvedTakeRemote {
		t.Errorf("--keep debe resolver j1 conservando la local: id=%q take=%v", sync.resolvedID, sync.resolvedTakeRemote)
	}
}

func TestSyncUnconfiguredFailsClearly(t *testing.T) {
	// Aísla del config real del usuario: datadir vacío + env de sync sin valor.
	t.Setenv("KANDEL_DATA_DIR", t.TempDir())
	t.Setenv("KANDEL_SYNC_URL", "")
	t.Setenv("KANDEL_SYNC_TOKEN", "")
	app, _, _, _, _ := newTestApp()
	sync := &fakeSync{}
	app.Sync = sync
	err := Dispatch(context.Background(), []string{"sync"}, app)
	if err == nil {
		t.Fatal("sync sin config debe fallar")
	}
	if !strings.Contains(err.Error(), "sync no configurado") {
		t.Errorf("el error debe ser claro sobre la config faltante: %v", err)
	}
	if sync.pushed || sync.pulled {
		t.Error("no debe intentar sincronizar sin config")
	}
}

func TestConfigSetRejectsInsecureSyncURL(t *testing.T) {
	t.Setenv("KANDEL_DATA_DIR", t.TempDir())
	app, _, _, _, _ := newTestApp()

	if err := Dispatch(context.Background(), []string{"config", "set", "sync_url", "http://midominio.com:8766"}, app); err == nil {
		t.Fatal("config set sync_url con http:// remoto debe fallar")
	}
	if err := Dispatch(context.Background(), []string{"config", "set", "sync_url", "https://midominio.com:8766"}, app); err != nil {
		t.Fatalf("config set sync_url con https:// debía pasar: %v", err)
	}
	if err := Dispatch(context.Background(), []string{"config", "set", "sync_url", "http://localhost:8766"}, app); err != nil {
		t.Fatalf("config set sync_url con localhost debía pasar: %v", err)
	}
}

func TestSyncRejectsInsecureRemoteURL(t *testing.T) {
	t.Setenv("KANDEL_DATA_DIR", t.TempDir())
	t.Setenv("KANDEL_SYNC_URL", "http://midominio.com:8766")
	t.Setenv("KANDEL_SYNC_TOKEN", "tok")
	app, _, _, _, _ := newTestApp()
	sync := &fakeSync{}
	app.Sync = sync

	err := Dispatch(context.Background(), []string{"sync"}, app)
	if err == nil || !strings.Contains(err.Error(), "https://") {
		t.Fatalf("sync con http:// remoto debe fallar exigiendo https://, fue: %v", err)
	}
	if sync.pushed || sync.pulled {
		t.Error("no debe ejecutar push/pull con sync_url insegura")
	}
}

func TestSyncReportsSchemaDrift(t *testing.T) {
	t.Setenv("KANDEL_SYNC_URL", "https://hub.ejemplo.com")
	t.Setenv("KANDEL_SYNC_TOKEN", "tok")
	app, _, _, out, _ := newTestApp()
	app.Sync = &fakeSync{pullResult: service.PullResult{Applied: 2, SchemaDrift: 1}}

	if err := Dispatch(context.Background(), []string{"sync", "--pull"}, app); err != nil {
		t.Fatalf("sync --pull: %v", err)
	}
	if !strings.Contains(out.String(), "versión más nueva") {
		t.Errorf("sync --pull con schemaDrift debe avisar al usuario: %q", out.String())
	}
}

// writeSeedRepo crea un directorio temporal con algo de documentación para que el recolector de
// fuentes del seed no devuelva vacío.
func writeSeedRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("# Proyecto\nUsa Postgres como base de datos."), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestSeedDryRunDoesNotSave(t *testing.T) {
	app, _, _, out, _ := newTestApp()
	seed := &fakeSeed{candidates: []service.SeedCandidate{
		{Type: "decision", Scope: "project", Title: "Motor de BD", Content: "Postgres"},
	}}
	app.Seed = seed
	dir := writeSeedRepo(t)

	args := []string{"seed", "--dir", dir, "--agent", "claude", "--dry-run"}
	if err := Dispatch(context.Background(), args, app); err != nil {
		t.Fatalf("seed --dry-run devolvió error: %v", err)
	}
	if seed.saved != nil {
		t.Errorf("dry-run no debe guardar nada, guardó %d", len(seed.saved))
	}
	if !strings.Contains(out.String(), "Motor de BD") {
		t.Errorf("debe listar el candidato: %q", out.String())
	}
	// El agente y las fuentes deben llegar al servicio.
	if seed.genInput.AgentCLI != "claude" || !strings.Contains(seed.genInput.Sources, "Postgres") {
		t.Errorf("entrada de Generate inesperada: %+v", seed.genInput)
	}
}

func TestSeedConfirmYesSaves(t *testing.T) {
	app, _, _, _, _ := newTestApp()
	seed := &fakeSeed{candidates: []service.SeedCandidate{
		{Type: "decision", Scope: "project", Title: "Motor de BD", Content: "Postgres"},
	}}
	app.Seed = seed
	app.In = strings.NewReader("y\n")
	dir := writeSeedRepo(t)

	args := []string{"seed", "--dir", dir, "--agent", "claude", "--project", "kandel"}
	if err := Dispatch(context.Background(), args, app); err != nil {
		t.Fatalf("seed devolvió error: %v", err)
	}
	if len(seed.saved) != 1 {
		t.Fatalf("se esperaba 1 guardado tras confirmar, hubo %d", len(seed.saved))
	}
	if seed.savedProject != "kandel" {
		t.Errorf("proyecto guardado = %q, se esperaba kandel", seed.savedProject)
	}
}

func TestSeedConfirmNoAborts(t *testing.T) {
	app, _, _, _, _ := newTestApp()
	seed := &fakeSeed{candidates: []service.SeedCandidate{
		{Type: "decision", Scope: "project", Title: "X", Content: "y"},
	}}
	app.Seed = seed
	app.In = strings.NewReader("n\n")
	dir := writeSeedRepo(t)

	if err := Dispatch(context.Background(), []string{"seed", "--dir", dir, "--agent", "claude"}, app); err != nil {
		t.Fatalf("seed devolvió error: %v", err)
	}
	if seed.saved != nil {
		t.Errorf("una respuesta negativa no debe guardar nada")
	}
}

func TestSeedNoAgentFails(t *testing.T) {
	t.Setenv("KANDEL_AGENT_CLI", "")
	t.Setenv("KANDEL_DATA_DIR", t.TempDir()) // sin config → no hay agente resoluble
	app, _, _, _, _ := newTestApp()
	app.Seed = &fakeSeed{}
	dir := writeSeedRepo(t)
	if err := Dispatch(context.Background(), []string{"seed", "--dir", dir}, app); err == nil {
		t.Fatal("seed sin agente configurado debe fallar")
	}
}

func TestSyncFullPideReposicion(t *testing.T) {
	t.Setenv("KANDEL_DATA_DIR", t.TempDir())
	t.Setenv("KANDEL_SYNC_URL", "http://localhost:8766")
	t.Setenv("KANDEL_SYNC_TOKEN", "tok")
	app, _, _, _, _ := newTestApp()
	sync := &fakeSync{}
	app.Sync = sync
	if err := Dispatch(context.Background(), []string{"sync", "--full"}, app); err != nil {
		t.Fatalf("sync --full devolvió error: %v", err)
	}
	if !sync.lastOpts.Full {
		t.Errorf("--full debe pedir la reposición completa: %+v", sync.lastOpts)
	}
	if err := Dispatch(context.Background(), []string{"sync", "--full", "--push"}, app); err == nil {
		t.Error("--full con --push debe rechazarse")
	}
}

func TestSyncAvisaTokenDebil(t *testing.T) {
	t.Setenv("KANDEL_DATA_DIR", t.TempDir())
	t.Setenv("KANDEL_SYNC_URL", "http://localhost:8766")
	t.Setenv("KANDEL_SYNC_TOKEN", "cadena1234")
	app, _, _, _, errBuf := newTestApp()
	app.Sync = &fakeSync{}
	if err := Dispatch(context.Background(), []string{"sync"}, app); err != nil {
		t.Fatalf("un token débil avisa pero no bloquea: %v", err)
	}
	if !strings.Contains(errBuf.String(), "gen-token") {
		t.Errorf("debe sugerir gen-token ante un token corto: %q", errBuf.String())
	}
}

func TestSyncStatus(t *testing.T) {
	t.Setenv("KANDEL_DATA_DIR", t.TempDir())
	t.Setenv("KANDEL_SYNC_URL", "http://localhost:8766")
	t.Setenv("KANDEL_SYNC_TOKEN", strings.Repeat("x", 43))
	app, _, _, out, _ := newTestApp()
	app.Sync = &fakeSync{status: service.SyncStatus{PendingMemories: 4, Cursor: 0, Conflicts: 1}}
	if err := Dispatch(context.Background(), []string{"sync", "status"}, app); err != nil {
		t.Fatalf("sync status devolvió error: %v", err)
	}
	got := out.String()
	for _, want := range []string{"http://localhost:8766", "43 caracteres", "el hub responde", "4 memoria(s)", "todavía no se bajó nada", "1 pendiente"} {
		if !strings.Contains(got, want) {
			t.Errorf("status debe incluir %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, strings.Repeat("x", 43)) {
		t.Error("status NO debe mostrar el token")
	}
}

func TestIsLoopbackAddr(t *testing.T) {
	cases := map[string]bool{
		"127.0.0.1:8766": true,
		"localhost:8766": true,
		"[::1]:8766":     true,
		":8766":          false,
		"0.0.0.0:8766":   false,
		"10.0.0.5:8766":  false,
		"basura":         false,
	}
	for addr, want := range cases {
		if got := isLoopbackAddr(addr); got != want {
			t.Errorf("isLoopbackAddr(%q) = %v, se esperaba %v", addr, got, want)
		}
	}
}

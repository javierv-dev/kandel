// Command kandel es el punto de entrada del binario. Construye las dependencias concretas
// (base de datos SQLite, embebedor Ollama, índice vectorial, servicios) y delega el despacho
// de comandos en el adaptador de entrada internal/port_in/cli. Es el único lugar donde se
// decide qué implementación concreta hay detrás de cada interfaz (wiring).
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/javierv-dev/kandel/internal/adapter/clock"
	"github.com/javierv-dev/kandel/internal/adapter/embedding"
	"github.com/javierv-dev/kandel/internal/adapter/gitrepo"
	"github.com/javierv-dev/kandel/internal/adapter/httpsync"
	"github.com/javierv-dev/kandel/internal/adapter/llm"
	"github.com/javierv-dev/kandel/internal/adapter/release"
	"github.com/javierv-dev/kandel/internal/adapter/sqlite"
	"github.com/javierv-dev/kandel/internal/config"
	"github.com/javierv-dev/kandel/internal/diagnostic"
	"github.com/javierv-dev/kandel/internal/hub"
	"github.com/javierv-dev/kandel/internal/port_in/cli"
	"github.com/javierv-dev/kandel/internal/ports"
	"github.com/javierv-dev/kandel/internal/service"
	"github.com/javierv-dev/kandel/internal/setup"
)

// installedAssetsProbe consulta la versión de los assets instalados de cualquier agente instalado
// para el chequeo de desalineación (§21 Eje 3). Cumple diagnostic.InstalledAssetsProbe.
type installedAssetsProbe struct{}

func (installedAssetsProbe) InstalledVersion() (string, bool, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", false, err
	}
	var (
		firstPresent string
		hasPresent   bool
	)
	for _, name := range setup.Names() {
		v, present, err := setup.InstalledVersion(name, home)
		if err != nil {
			return "", false, err
		}
		if present && v != thisVersion() {
			return v, true, nil
		}
		if present && !hasPresent {
			firstPresent = v
			hasPresent = true
		}
	}
	if hasPresent {
		return firstPresent, true, nil
	}
	return "", false, nil
}

func thisVersion() string { return version }

// version, commit y buildDate se inyectan en tiempo de compilación con
// -ldflags "-X main.version=... -X main.commit=... -X main.buildDate=..." (§21 Eje 5).
// En construcciones locales sin release conservan estos valores por defecto.
var (
	version   = "dev"
	commit    = ""
	buildDate = ""
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "kandel:", err)
		os.Exit(1)
	}
}

// run construye la App con sus dependencias y despacha el comando. Se separa de main para que
// el manejo de errores quede en un solo sitio y el código sea testeable.
func run(args []string) error {
	ctx := context.Background()

	dbPath, err := databasePath()
	if err != nil {
		return err
	}
	db, err := sqlite.Open(ctx, dbPath)
	if err != nil {
		return err
	}
	defer db.Close()

	// Versión de esquema ya migrada, para el diagnóstico de `kandel version` (§21 Eje 5). Si la
	// lectura falla queda en 0; no es motivo para abortar el arranque.
	schemaVersion, _ := db.SchemaVersion(ctx)

	// Adaptadores concretos detrás de los ports.
	clk := clock.System{}
	memoryRepo := sqlite.NewMemoryRepo(db)
	sessionRepo := sqlite.NewSessionRepo(db)
	promptRepo := sqlite.NewPromptRepo(db)
	relationRepo := sqlite.NewRelationRepo(db)
	syncRepo := sqlite.NewSyncRepo(db)
	usageRepo := sqlite.NewUsageRepo(db)
	vectorIndex := sqlite.NewVectorIndex(db)
	titleVectorIndex := sqlite.NewTitleVectorIndex(db)
	uow := sqlite.NewUnitOfWork(db)
	agentRunner := llm.LiveFromEnv()
	embedder := newEmbedder()

	// Casos de uso (service/).
	memoryService := service.NewMemoryService(memoryRepo, syncRepo, uow, clk, embedder, vectorIndex,
		service.WithWarnLogger(embeddingWarnLogger()),
		service.WithTitleVectors(titleVectorIndex),
		service.WithRelations(relationRepo),
		service.WithUsageRebaser(usageRepo))
	sessionService := service.NewSessionService(sessionRepo, syncRepo, uow, clk)
	handoffService := service.NewHandoffService(sqlite.NewHandoffRepo(db), sessionRepo, uow, clk)
	lifecycleService := service.NewLifecycleService(memoryRepo)
	promptService := service.NewPromptService(promptRepo, syncRepo, uow, clk)
	conflictService := service.NewConflictService(memoryRepo, vectorIndex, embedder, relationRepo, agentRunner, uow, clk,
		service.WithDetectionTuning(conflictCutoff(), conflictTopK()),
		service.WithFactualTuning(conflictFactualCutoff()),
		service.WithTitleGate(titleVectorIndex, conflictTitleCutoff()))
	// El backfill de vectores engancha la detección de conflictos diferida: al ponerse al día los
	// vectores, se barren las normativas sin verificar (§20.F). Acoplamiento flojo vía callback.
	embeddingService := service.NewEmbeddingService(memoryRepo, embedder, vectorIndex,
		service.WithPostBackfill(detectionSweep(conflictService)),
		service.WithTitleBackfill(titleVectorIndex))
	syncClient := httpsync.NewClient(config.Resolve(config.SyncURL))
	// El cursor del change-feed se ata al hub (URL + token): cambiar de hub arranca de cero en vez de
	// arrastrar un cursor ajeno que haría saltarse filas.
	syncService := service.NewSyncService(syncRepo, syncClient, memoryRepo, uow, config.Resolve(config.SyncToken),
		service.WithSyncHubURL(config.Resolve(config.SyncURL)))
	normativeWarning := service.WithNormativeThreshold(normativeThreshold())
	if config.ReviewAutoEnabled() {
		normativeWarning = service.WithoutNormativeWarning()
	}
	contextService := service.NewContextService(memoryRepo, relationRepo,
		normativeWarning,
		service.WithJournalOpen(contextJournalOpen()),
		service.WithSyncConflicts(syncRepo))
	usageService := service.NewUsageService(usageRepo, memoryRepo, clk)
	reviewService := service.NewReviewService(memoryRepo, usageRepo, sqlite.NewReviewRepo(db), gitrepo.Inspector{}, uow, clk, reviewMax(), reviewInterval())
	projectMigrator := service.NewProjectMigrator(memoryRepo, sessionRepo, promptRepo, uow)
	threadService := service.NewThreadService(memoryRepo, relationRepo, uow, clk)
	// El seed construye su generador bajo demanda: el agente y el modelo se resuelven en el comando
	// (flags > entorno > config), no aquí, porque dependen de cómo se invoque.
	seedService := service.NewSeedService(memoryService, llm.Generator)
	// Chequeo de versión nueva (§21 Eje 6): única llamada de red saliente, opcional y cacheada.
	updateChecker := release.NewChecker()
	doctor := diagnostic.NewRunner(
		sqlite.NewDatabaseCheck(db),
		diagnostic.EmbedderCheck{Embedder: embedder, Provider: config.Resolve(config.EmbedProvider)},
		diagnostic.PendingEmbeddingsCheck{Vectors: vectorIndex, TitleVectors: titleVectorIndex, Model: embedder.Model()},
		diagnostic.InstalledAssetsCheck{Running: version, Probe: installedAssetsProbe{}},
		diagnostic.LatestReleaseCheck{Running: version, Checker: updateChecker},
		diagnostic.MemoryUsageCheck{Usage: usageService},
	)

	app := &cli.App{
		Memory:        memoryService,
		Session:       sessionService,
		SessionLookup: sessionRepo,
		Handoff:       handoffService,
		Lifecycle:     lifecycleService,
		Embedding:     embeddingService,
		Prompt:        promptService,
		Doctor:        doctor,
		Conflict:      conflictService,
		Sync:          syncService,
		Context:       contextService,
		Usage:         usageService,
		Review:        reviewService,
		Project:       projectMigrator,
		Seed:          seedService,
		Thread:        threadService,
		Maintenance:   sqlite.NewMaintenance(db),
		In:            os.Stdin,
		Out:           os.Stdout,
		Err:           os.Stderr,
		Version:       version,
		Commit:        commit,
		BuildDate:     buildDate,
		Schema:        schemaVersion,
		Update:        updateChecker,
		// OpenHub abre la base del hub bajo demanda (solo `serve --sync-hub` en modo backup), separada
		// de la del cliente: el hub es un almacén sin lógica de dominio.
		OpenHub: func(ctx context.Context) (hub.Store, func() error, error) {
			dir, err := config.DefaultDir()
			if err != nil {
				return nil, nil, err
			}
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return nil, nil, fmt.Errorf("crear el directorio de datos %q: %w", dir, err)
			}
			store, err := sqlite.OpenHubStore(ctx, filepath.Join(dir, hubFileName))
			if err != nil {
				return nil, nil, err
			}
			return store, store.Close, nil
		},
		HubBackup: func(ctx context.Context, dest string) error {
			path, err := hubDatabasePath()
			if err != nil {
				return err
			}
			return sqlite.BackupHub(ctx, path, dest)
		},
		HubRestore: func(ctx context.Context, src string) (string, error) {
			path, err := hubDatabasePath()
			if err != nil {
				return "", err
			}
			return sqlite.RestoreHub(ctx, src, path)
		},
	}
	return cli.Dispatch(ctx, args, app)
}

// hubFileName es la base del hub dentro del directorio de datos.
const hubFileName = "hub.db"

func hubDatabasePath() (string, error) {
	dir, err := config.DefaultDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, hubFileName), nil
}

// databasePath resuelve la ruta del archivo SQLite. KANDEL_DATA_DIR la sobreescribe; por
// defecto vive en ~/.kandel/kandel.db (mismo lugar que el proyecto viejo).
func databasePath() (string, error) {
	dataDir := strings.TrimSpace(os.Getenv("KANDEL_DATA_DIR"))
	if dataDir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("no se pudo resolver el directorio del usuario: %w", err)
		}
		dataDir = filepath.Join(home, ".kandel")
	}
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return "", fmt.Errorf("no se pudo crear el directorio de datos %q: %w", dataDir, err)
	}
	return filepath.Join(dataDir, "kandel.db"), nil
}

// detectionSweep envuelve el barrido de detección de conflictos como el callback que dispara el
// backfill de vectores. Registra el resultado; nunca propaga error (es best-effort).
func detectionSweep(c *service.ConflictService) func(context.Context) {
	return func(ctx context.Context) {
		n, err := c.SweepDetection(ctx)
		switch {
		case errors.Is(err, llm.ErrJudgePaused):
			// Juez pausado tras alcanzar el límite de intentos: ya quedó registrado en alerts.json.
		case err != nil:
			log.Printf("detección de conflictos: error tras %d normativa(s): %v", n, err)
		case n > 0:
			log.Printf("detección de conflictos: %d normativa(s) verificada(s)", n)
		}
	}
}

// conflictCutoff lee el corte de similitud de la detección de KANDEL_CONFLICT_SIM_CUTOFF; 0 (o
// inválido) deja el valor por defecto del servicio.
func conflictCutoff() float64 {
	raw := strings.TrimSpace(config.Resolve(config.ConflictCutoff))
	if raw == "" {
		return 0
	}
	f, err := strconv.ParseFloat(raw, 64)
	if err != nil || f <= 0 {
		return 0
	}
	return f
}

// conflictFactualCutoff lee el corte de la pasada de supersede factual de
// KANDEL_CONFLICT_FACTUAL_CUTOFF; 0 (o inválido) deja el valor por defecto del servicio.
func conflictFactualCutoff() float64 {
	raw := strings.TrimSpace(config.Resolve(config.ConflictFactualCutoff))
	if raw == "" {
		return 0
	}
	f, err := strconv.ParseFloat(raw, 64)
	if err != nil || f <= 0 {
		return 0
	}
	return f
}

// conflictTitleCutoff lee el corte del portón por título de KANDEL_CONFLICT_TITLE_CUTOFF; 0 (o
// inválido) deja el valor por defecto del servicio.
func conflictTitleCutoff() float64 {
	raw := strings.TrimSpace(config.Resolve(config.ConflictTitleCutoff))
	if raw == "" {
		return 0
	}
	f, err := strconv.ParseFloat(raw, 64)
	if err != nil || f <= 0 {
		return 0
	}
	return f
}

// reviewMax y reviewInterval leen los límites de la revisión; 0 (o inválido) deja los del servicio.
func reviewMax() int {
	n, _ := strconv.Atoi(strings.TrimSpace(config.Resolve(config.ReviewMax)))
	return n
}

func reviewInterval() time.Duration {
	d, _ := time.ParseDuration(strings.TrimSpace(config.Resolve(config.ReviewInterval)))
	return d
}

// conflictTopK lee el top-K de la detección de KANDEL_CONFLICT_TOPK; 0 (o inválido) deja el valor
// por defecto del servicio.
func conflictTopK() int {
	raw := strings.TrimSpace(config.Resolve(config.ConflictTopK))
	if raw == "" {
		return 0
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return 0
	}
	return n
}

// normativeThreshold lee el umbral del aviso "demasiadas normativas" de KANDEL_NORMATIVE_THRESHOLD;
// 0 (o inválido) deja el valor por defecto del servicio.
func normativeThreshold() int {
	raw := strings.TrimSpace(config.Resolve(config.NormativeThreshold))
	if raw == "" {
		return 0
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return 0
	}
	return n
}

// contextJournalOpen lee de KANDEL_CONTEXT_JOURNAL_OPEN cuántos hilos de bitácora abiertos lista el
// bloque de arranque; 0 (o inválido) deja el valor por defecto del servicio.
func contextJournalOpen() int {
	raw := strings.TrimSpace(config.Resolve(config.ContextJournalOpen))
	if raw == "" {
		return 0
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return 0
	}
	return n
}

// newEmbedder construye el embebedor según embed_provider. Una config inválida (proveedor
// desconocido, URL insegura, falta el modelo) NO aborta el arranque: kandel corre en cada hook del
// agente y fallar ahí rompería todas las sesiones. Se devuelve un embebedor inutilizable que
// lleva el motivo; las memorias se guardan sin vector y `kandel doctor` muestra qué corregir.
func newEmbedder() ports.Embedder {
	model := config.Resolve(config.EmbedModel)
	provider := strings.ToLower(strings.TrimSpace(config.Resolve(config.EmbedProvider)))
	switch provider {
	case "", config.ProviderOllama:
		return embedding.NewOllama(
			config.Resolve(config.OllamaHost),
			model,
			embedDimensions(),
			embedding.WithKeepAlive(config.Resolve(config.EmbedKeepAlive)),
			embedding.WithNumCtx(config.Resolve(config.EmbedNumCtx)),
		)
	case config.ProviderOpenAI:
		baseURL := config.Resolve(config.EmbedBaseURL)
		if err := config.ValidateEmbedBaseURL(baseURL); err != nil {
			return embedding.NewUnavailable(model, err)
		}
		emb, err := embedding.NewOpenAI(baseURL, config.Resolve(config.EmbedAPIKey), model, embedDimensions())
		if err != nil {
			return embedding.NewUnavailable(model, err)
		}
		return emb
	default:
		return embedding.NewUnavailable(model, config.ValidateEmbedProvider(provider))
	}
}

// embedDimensions lee la dimensión del vector de KANDEL_EMBED_DIMENSIONS; 0 deja que el
// embebedor use su valor por defecto.
func embedDimensions() int {
	raw := strings.TrimSpace(config.Resolve(config.EmbedDimensions))
	if raw == "" {
		return 0
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// embeddingWarnLogger devuelve el destino de los avisos del MemoryService (p. ej. "memoria guardada
// sin vector porque el embebedor está caído"). Anexa al log de embeddings (~/.kandel/logs/embeddings.log,
// o KANDEL_LOG_DIR si está definido). Si no se puede resolver la ruta, escribe a stderr. Nunca
// entra en pánico: la observabilidad es deseable, no crítica.
func embeddingWarnLogger() func(string, ...any) {
	dir := strings.TrimSpace(config.Resolve(config.LogDir))
	if dir == "" {
		if home, err := os.UserHomeDir(); err == nil {
			dir = filepath.Join(home, ".kandel", "logs")
		}
	}
	return func(format string, args ...any) {
		line := time.Now().Format("2006-01-02 15:04:05") + " [embeddings] " + fmt.Sprintf(format, args...) + "\n"
		if dir == "" {
			fmt.Fprint(os.Stderr, line)
			return
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			fmt.Fprint(os.Stderr, line)
			return
		}
		f, err := os.OpenFile(filepath.Join(dir, "embeddings.log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err != nil {
			fmt.Fprint(os.Stderr, line)
			return
		}
		defer f.Close()
		_, _ = f.WriteString(line)
	}
}

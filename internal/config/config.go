// Package config centraliza la configuración de kandel en un único origen. Cada opción se resuelve
// por la cadena de precedencia: variable de entorno > archivo ~/.kandel/config > default interno.
// El mismo registro de claves genera un archivo autodocumentado (todas las claves comentadas con su
// default), para que la superficie de configuración sea descubrible. Reemplaza al antiguo paquete
// agentconf: kandel deja de sangrar sus ajustes en archivos ajenos (p. ej. ~/.claude.json).
//
// Dos ajustes NO viven en el archivo, a propósito:
//   - el directorio de datos (KANDEL_DATA_DIR) localiza el propio archivo → sería huevo-gallina;
//   - el proyecto es contexto por-invocación (flag o detección git del directorio), no un ajuste
//     persistente.
//
// El primero queda por entorno/flag; el segundo, por flag/detección.
package config

import (
	"bufio"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Key describe una opción configurable de kandel. El mismo valor sirve para resolverla (File+Env) y
// para documentarla en el archivo autodocumentado (Default+Doc).
type Key struct {
	// File es la clave dentro del archivo de configuración (p. ej. "agent_cli").
	File string
	// Env es la variable de entorno equivalente, que tiene prioridad sobre el archivo (p. ej.
	// "KANDEL_AGENT_CLI").
	Env string
	// Default es el valor efectivo cuando ni el entorno ni el archivo fijan la clave. Vacío significa
	// que el consumidor interpreta la ausencia (p. ej. "que el servicio use su propio default").
	Default string
	// Doc es la descripción corta que acompaña a la clave en el archivo autodocumentado.
	Doc string
}

// Claves reconocidas. Cada una se resuelve con Resolve y se documenta con Render. El orden de esta
// lista es el orden en que aparecen en el archivo generado.
var (
	// AgentCLI es el agente activo que juzga conflictos y siembra (uno solo). Vacío = sin agente
	// configurado (el juez cae a Noop, ver internal/adapter/llm).
	AgentCLI = Key{File: "agent_cli", Env: "KANDEL_AGENT_CLI", Default: "",
		Doc: "agente activo que juzga conflictos y siembra (p. ej. claude, opencode, pi)"}
	// JudgeModel es el modelo que usa el juez de conflictos; vacío deja que el adaptador elija el suyo.
	JudgeModel = Key{File: "judge_model", Env: "KANDEL_JUDGE_MODEL", Default: "",
		Doc: "modelo del juez de conflictos; vacío = default del adaptador (haiku en claude, opencode/deepseek-v4.1-flash-free#high en opencode, gemini-3-8-flash en pi)"}
	// SeedModel es el modelo que usa el seed por defecto; vacío deja que el adaptador elija el suyo.
	SeedModel = Key{File: "seed_model", Env: "KANDEL_SEED_MODEL", Default: "",
		Doc: "modelo del seed (generación); vacío = default del adaptador"}
	// OllamaHost es el host del servidor Ollama (embebedor).
	OllamaHost = Key{File: "ollama_host", Env: "KANDEL_OLLAMA_HOST", Default: "http://127.0.0.1:11434",
		Doc: "host del servidor Ollama (embebedor)"}
	// EmbedProvider elige el embebedor: "ollama" (local, default) u "openai" (cualquier proveedor
	// con el endpoint /embeddings de OpenAI: Cloudflare Workers AI, TokenRouter, OpenAI...).
	EmbedProvider = Key{File: "embed_provider", Env: "KANDEL_EMBED_PROVIDER", Default: ProviderOllama,
		Doc: "proveedor de embeddings: ollama (local) u openai (API compatible con OpenAI; requiere embed_base_url y embed_model)"}
	// EmbedBaseURL es la raíz de la API del proveedor openai, sin /embeddings. Solo con embed_provider=openai.
	EmbedBaseURL = Key{File: "embed_base_url", Env: "KANDEL_EMBED_BASE_URL", Default: "",
		Doc: "URL base del proveedor openai, sin /embeddings (https:// en remoto; p. ej. https://api.cloudflare.com/client/v4/accounts/<id>/ai/v1)"}
	// EmbedAPIKey es la clave del proveedor openai (va como Bearer). Es un secreto: mejor por
	// variable de entorno o en el archivo de config, nunca en el repo.
	EmbedAPIKey = Key{File: "embed_api_key", Env: "KANDEL_EMBED_API_KEY", Default: "",
		Doc: "clave (Bearer) del proveedor openai; secreto; vacío = sin autenticación (solo servidores locales)"}
	// EmbedModel es el modelo de embeddings. Es contrato de datos: cambiarlo obliga a re-embedding total.
	EmbedModel = Key{File: "embed_model", Env: "KANDEL_EMBED_MODEL", Default: "qwen3-embedding:0.6b",
		Doc: "modelo de embeddings (cambiarlo obliga a re-embedding total); con openai usa el nombre del proveedor (p. ej. @cf/qwen/qwen3-embedding-0.6b)"}
	// EmbedDimensions es la dimensión del vector; vacío deja el default del embebedor (1024 para
	// qwen3-embedding:0.6b). Con el proveedor openai, si se fija, se envía en el campo `dimensions`.
	EmbedDimensions = Key{File: "embed_dimensions", Env: "KANDEL_EMBED_DIMENSIONS", Default: "",
		Doc: "dimensión del vector; vacío = default del embebedor (1024 para qwen3-embedding:0.6b); con openai se pide al proveedor (solo modelos Matryoshka)"}
	// EmbedNumCtx limita el contexto (options.num_ctx) con el que Ollama carga el embebedor. Sin
	// límite, el modelo carga con su contexto máximo y el KV cache multiplica la huella en memoria
	// (qwen3-embedding: ~6.3 GB a 32K vs ~1.5 GB a 4096). 4096 tokens cubre con holgura la memoria
	// más larga; vacío o 0 = no enviar (contexto máximo del modelo).
	EmbedNumCtx = Key{File: "embed_num_ctx", Env: "KANDEL_EMBED_NUM_CTX", Default: "4096",
		Doc: "contexto (num_ctx) con el que se carga el embebedor; acota su huella en memoria; vacío = máximo del modelo"}
	// EmbedKeepAlive controla cuánto mantiene Ollama el modelo de embeddings cargado en memoria tras
	// cada petición (campo keep_alive de /api/embed). "-1" lo deja cargado indefinidamente para eliminar
	// el arranque en frío (qwen3-embedding:0.6b ocupa ~1.5 GB con num_ctx 4096). Acepta también una duración ("1h", "30m") o "0" para
	// descargarlo al instante. Se envía por petición, así que solo afecta al modelo de kandel, no al
	// resto del servidor Ollama del usuario. Vacío = no enviar el campo (deja el default de Ollama, ~5m).
	EmbedKeepAlive = Key{File: "embed_keep_alive", Env: "KANDEL_EMBED_KEEP_ALIVE", Default: "-1",
		Doc: "cuánto mantiene Ollama el embebedor cargado (keep_alive); -1 = siempre, '1h'/'30m' = duración, 0 = descargar ya, vacío = default de Ollama"}
	// Port es el puerto del daemon HTTP (mismo origen de verdad para hooks y servidor).
	Port = Key{File: "port", Env: "KANDEL_PORT", Default: "8765",
		Doc: "puerto del daemon HTTP"}
	// SyncURL es la URL del hub de sincronización (change-feed). Vacío = sync deshabilitado.
	SyncURL = Key{File: "sync_url", Env: "KANDEL_SYNC_URL", Default: "",
		Doc: "URL del hub de sincronización (https://... en remoto; http:// solo localhost/127.0.0.1); vacío = sync deshabilitado"}
	// SyncToken es el token de auth y namespace del usuario en el hub. Es a la vez identidad y secreto:
	// debe ser aleatorio y de alta entropía (usa `kandel config gen-token`), no escrito a mano. Vacío =
	// sync deshabilitado.
	SyncToken = Key{File: "sync_token", Env: "KANDEL_SYNC_TOKEN", Default: "",
		Doc: "token de auth/namespace del hub (secreto de alta entropía; usa `kandel config gen-token`); vacío = sync deshabilitado"}
	// SyncHubAddr es la dirección donde escucha el hub (solo la máquina que lo hospeda: `serve
	// --sync-hub`). Distinta del daemon (Port, 8765) para poder correr ambos en la misma máquina.
	// El default es loopback: sin TLS propio, el hub solo debe hablar con un reverse proxy local (Caddy)
	// que termine el HTTPS. Para exponerlo directo hay que fijar TLS (sync_hub_tls_cert/key) y una
	// dirección pública (p. ej. ":8766").
	SyncHubAddr = Key{File: "sync_hub_addr", Env: "KANDEL_SYNC_HUB_ADDR", Default: "127.0.0.1:8766",
		Doc: "dirección de escucha del hub de sync (host:puerto); default solo loopback; solo para `serve --sync-hub`"}
	// SyncHubTLSCert y SyncHubTLSKey activan HTTPS nativo en el hub (sin reverse proxy): útil en una LAN
	// o en Tailscale, donde no hay un dominio público para Caddy. Deben fijarse ambos o ninguno.
	SyncHubTLSCert = Key{File: "sync_hub_tls_cert", Env: "KANDEL_SYNC_HUB_TLS_CERT", Default: "",
		Doc: "ruta al certificado TLS (PEM) para que el hub sirva HTTPS directo; vacío = HTTP (detrás de proxy); solo `serve --sync-hub`"}
	SyncHubTLSKey = Key{File: "sync_hub_tls_key", Env: "KANDEL_SYNC_HUB_TLS_KEY", Default: "",
		Doc: "ruta a la clave privada TLS (PEM) del hub; va junto con sync_hub_tls_cert; solo `serve --sync-hub`"}
	// SyncHubRate es el límite de peticiones por minuto y por IP del hub (rate limit, defensa en
	// profundidad contra fuerza bruta sobre el token). "0" lo desactiva. Solo para `serve --sync-hub`.
	SyncHubRate = Key{File: "sync_hub_rate", Env: "KANDEL_SYNC_HUB_RATE", Default: "120",
		Doc: "límite de peticiones por minuto por IP del hub (rate limit); 0 desactiva; solo `serve --sync-hub`"}
	// SyncHubMode elige dónde guarda el hub: "relay" (puente, solo en RAM) o "backup" (en hub.db). El
	// default es backup para no cambiar las instalaciones existentes. El flag --mode tiene prioridad.
	SyncHubMode = Key{File: "sync_hub_mode", Env: "KANDEL_SYNC_HUB_MODE", Default: HubModeBackup,
		Doc: "modo del hub: backup (guarda en hub.db) o relay (solo en RAM, se vacía al apagarlo); solo `serve --sync-hub`"}
	// SyncHubBackupDir, SyncHubBackupInterval y SyncHubBackupKeep gobiernan las copias con fecha de
	// hub.db. Solo en modo backup: en relay no hay nada en disco que copiar.
	SyncHubBackupDir = Key{File: "sync_hub_backup_dir", Env: "KANDEL_SYNC_HUB_BACKUP_DIR", Default: "",
		Doc: "carpeta de las copias con fecha del hub; vacío = <datos>/hub-backups; la usan `serve --sync-hub` (modo backup) y `kandel hub backup`"}
	SyncHubBackupInterval = Key{File: "sync_hub_backup_interval", Env: "KANDEL_SYNC_HUB_BACKUP_INTERVAL", Default: "24h",
		Doc: "cada cuánto copia el hub su base (p. ej. 12h, 24h); 0 desactiva; solo `serve --sync-hub` en modo backup"}
	SyncHubBackupKeep = Key{File: "sync_hub_backup_keep", Env: "KANDEL_SYNC_HUB_BACKUP_KEEP", Default: "14",
		Doc: "cuántas copias con fecha se conservan (mínimo 1); solo `serve --sync-hub` en modo backup"}
	// SyncAuto habilita los disparadores automáticos de sync (push al cerrar la sesión, pull al
	// iniciarla y sincronización periódica del daemon). Opt-in a propósito: red en cada sesión no es para todos.
	// Vacío/false = solo los caminos manuales (CLI/MCP). Requiere además SyncURL + SyncToken.
	SyncAuto = Key{File: "sync_auto", Env: "KANDEL_SYNC_AUTO", Default: "",
		Doc: "disparadores automáticos de sync (push al cerrar, pull al iniciar, timer); 'true' los activa; vacío = solo manual"}
	// SyncInterval es cada cuánto sincroniza el daemon (sube y baja; red de seguridad si el Stop hook no
	// dispara). Solo activo con SyncAuto. Vacío = default (5m); "0" desactiva el timer.
	SyncInterval = Key{File: "sync_interval", Env: "KANDEL_SYNC_INTERVAL", Default: "",
		Doc: "intervalo de la sincronización periódica del daemon (p. ej. 5m); vacío = default (5m); 0 desactiva"}
	// LogDir es el directorio de logs; vacío = ~/.kandel/logs.
	LogDir = Key{File: "log_dir", Env: "KANDEL_LOG_DIR", Default: "",
		Doc: "directorio de logs; vacío = ~/.kandel/logs"}
	// ConflictCutoff es el corte de similitud del juez de conflictos; vacío = default del servicio.
	ConflictCutoff = Key{File: "conflict_sim_cutoff", Env: "KANDEL_CONFLICT_SIM_CUTOFF", Default: "",
		Doc: "corte de similitud del juez de conflictos (0..1); vacío = default del servicio (0.85)"}
	// ConflictTopK es el top-K de candidatas que juzga la detección; vacío = default del servicio.
	ConflictTopK = Key{File: "conflict_topk", Env: "KANDEL_CONFLICT_TOPK", Default: "",
		Doc: "top-K de candidatas del juez; vacío = default del servicio (3)"}
	// ConflictFactualCutoff es el corte de la pasada de supersede factual; vacío = default del servicio.
	ConflictFactualCutoff = Key{File: "conflict_factual_cutoff", Env: "KANDEL_CONFLICT_FACTUAL_CUTOFF", Default: "",
		Doc: "corte de similitud de la pasada de supersede factual (0..1); vacío = default del servicio (0.90)"}
	// ConflictTitleCutoff es el corte del portón por título de la detección de casi-duplicados; vacío = default.
	ConflictTitleCutoff = Key{File: "conflict_title_cutoff", Env: "KANDEL_CONFLICT_TITLE_CUTOFF", Default: "",
		Doc: "corte de similitud del portón por título de casi-duplicados (0..1); vacío = default del servicio (0.88)"}
	// NormativeThreshold es el umbral del aviso "demasiadas normativas"; vacío = default del servicio.
	NormativeThreshold = Key{File: "normative_threshold", Env: "KANDEL_NORMATIVE_THRESHOLD", Default: "",
		Doc: "umbral del aviso 'demasiadas normativas'; vacío = default del servicio (50)"}
	// ReviewEnabled activa el aviso de inicio de sesión que pide revisar memorias contra el repositorio.
	// Apagado por defecto: lanza un subagente, que consume cuota del usuario. `kandel review` y la tool
	// mem_review funcionan igual.
	ReviewEnabled = Key{File: "review_enabled", Env: "KANDEL_REVIEW_ENABLED", Default: "",
		Doc: "pide al iniciar sesión revisar memorias desactualizadas con un subagente (solo Claude Code); vacío = desactivado"}
	// ReviewMax acota cuántas memorias entran en una revisión; vacío = default del servicio.
	ReviewMax = Key{File: "review_max", Env: "KANDEL_REVIEW_MAX", Default: "",
		Doc: "memorias por revisión; vacío = default del servicio (10)"}
	// ReviewInterval es la espera mínima entre revisiones automáticas de un proyecto; vacío = default.
	ReviewInterval = Key{File: "review_interval", Env: "KANDEL_REVIEW_INTERVAL", Default: "",
		Doc: "espera entre revisiones automáticas de un proyecto (p. ej. 12h); vacío = default del servicio (24h)"}
	// RelevanceThreshold es el umbral de similitud de la inyección de memoria por relevancia (hook
	// UserPromptSubmit); vacío = default del servicio. Sube para inyectar menos (solo lo muy afín),
	// baja para inyectar más (arriesga ruido).
	RelevanceThreshold = Key{File: "relevance_threshold", Env: "KANDEL_RELEVANCE_THRESHOLD", Default: "",
		Doc: "umbral de similitud de la inyección por relevancia (0..1); vacío = default del servicio (0.45)"}
	// RelevanceLimit es el top-K de memorias que la inyección por relevancia trae por prompt; vacío = default.
	RelevanceLimit = Key{File: "relevance_limit", Env: "KANDEL_RELEVANCE_LIMIT", Default: "",
		Doc: "top-K de memorias de la inyección por relevancia; vacío = default del servicio (3)"}
	// ContextJournalOpen acota cuántos hilos de bitácora abiertos ("estado actual") lista el bloque de
	// arranque; vacío = default del servicio. Es el único contenido de memoria que se paga SIEMPRE al
	// abrir sesión, así que bajarlo es la palanca más barata para adelgazar el arranque.
	ContextJournalOpen = Key{File: "context_journal_open", Env: "KANDEL_CONTEXT_JOURNAL_OPEN", Default: "",
		Doc: "hilos de bitácora abiertos que lista el arranque; vacío = default del servicio (3)"}
	// BackfillInterval es cada cuánto el daemon barre y reembebe memorias sin vector; vacío = default;
	// "0" desactiva el barrido.
	BackfillInterval = Key{File: "backfill_interval", Env: "KANDEL_BACKFILL_INTERVAL", Default: "",
		Doc: "intervalo del barrido de backfill (p. ej. 90s, 5m); vacío = default (2m); 0 desactiva"}
	// UpdateCheck controla el chequeo de versión nueva; "off" lo desactiva (offline-first estricto).
	UpdateCheck = Key{File: "update_check", Env: "KANDEL_UPDATE_CHECK", Default: "",
		Doc: "chequeo de versión nueva; 'off' lo desactiva"}
	// MaintenanceInterval es cada cuánto el daemon ejecuta el barrido de mantenimiento (WAL y purga); vacío = default (1h); 0 desactiva.
	MaintenanceInterval = Key{File: "maintenance_interval", Env: "KANDEL_MAINTENANCE_INTERVAL", Default: "",
		Doc: "intervalo del barrido de mantenimiento de BD; vacío = default (1h); 0 desactiva"}
	// InstalledAgents es el conjunto de agentes con kandel instalado (lista separada por comas). Lo
	// gestionan install/uninstall; no se edita a mano. Sirve para validar el cambio de agente activo.
	InstalledAgents = Key{File: "installed_agents", Env: "KANDEL_INSTALLED_AGENTS", Default: "",
		Doc: "agentes con kandel instalado (gestionado por install/uninstall; no editar a mano)"}
	// ProjectMismatchWarn controla el aviso de discrepancia cuando el nombre de la carpeta raíz del
	// proyecto difiere del nombre del remoto git. Puede ser "off" (oculta para todos) o una lista de
	// proyectos/carpetas separados por comas donde el usuario pidió ocultar el aviso. Vacío = mostrar siempre.
	ProjectMismatchWarn = Key{File: "project_mismatch_warn", Env: "KANDEL_PROJECT_MISMATCH_WARN", Default: "",
		Doc: "aviso de discrepancia de nombre de proyecto (carpeta vs git remote); vacío = mostrar siempre, 'off' = ocultar todos, o lista de proyectos separados por comas a silenciar"}
	// ConflictMaxAttempts es el máximo de fallos consecutivos del juez LLM antes de pausar los
	// reintentos automáticos en segundo plano y registrar un aviso para el agente principal.
	ConflictMaxAttempts = Key{File: "conflict_max_attempts", Env: "KANDEL_CONFLICT_MAX_ATTEMPTS", Default: "",
		Doc: "máximo de fallos consecutivos del juez antes de pausar reintentos y avisar al agente; vacío = default (5)"}
)

// Keys es el registro completo, en orden de aparición en el archivo generado.
var Keys = []Key{
	AgentCLI, JudgeModel, SeedModel, EmbedProvider, OllamaHost, EmbedBaseURL, EmbedAPIKey, EmbedModel, EmbedDimensions, EmbedNumCtx, EmbedKeepAlive, Port, SyncURL, SyncToken, SyncHubAddr, SyncHubRate, SyncHubTLSCert, SyncHubTLSKey, SyncHubMode, SyncHubBackupDir, SyncHubBackupInterval, SyncHubBackupKeep, SyncAuto, SyncInterval, LogDir,
	ConflictCutoff, ConflictTopK, ConflictFactualCutoff, ConflictTitleCutoff, ConflictMaxAttempts, NormativeThreshold, ReviewEnabled, ReviewMax, ReviewInterval, RelevanceThreshold, RelevanceLimit, ContextJournalOpen, BackfillInterval, UpdateCheck, MaintenanceInterval, InstalledAgents, ProjectMismatchWarn,
}

// configFileName es el nombre del archivo dentro del directorio de datos.
const configFileName = "config"

// FilePath devuelve la ruta del archivo de configuración dentro del directorio dado.
func FilePath(dir string) string {
	return filepath.Join(dir, configFileName)
}

// DefaultDir resuelve el directorio de datos de kandel: KANDEL_DATA_DIR si está definido, si no
// ~/.kandel. Es el mismo criterio que usa la base de datos, para que config y datos convivan.
func DefaultDir() (string, error) {
	if dir := strings.TrimSpace(os.Getenv("KANDEL_DATA_DIR")); dir != "" {
		return dir, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("no se pudo resolver el directorio del usuario: %w", err)
	}
	return filepath.Join(home, ".kandel"), nil
}

// Source indica de dónde salió el valor efectivo de una clave (para que `kandel config list` muestre
// el origen y no confunda un env que pisa el archivo).
type Source int

const (
	// SourceDefault: ni el entorno ni el archivo la fijan; se usa el default interno.
	SourceDefault Source = iota
	// SourceFile: la fija el archivo ~/.kandel/config.
	SourceFile
	// SourceEnv: la fija una variable de entorno (pisa al archivo).
	SourceEnv
)

// String describe el origen en español para la salida de `kandel config list`.
func (s Source) String() string {
	switch s {
	case SourceEnv:
		return "entorno"
	case SourceFile:
		return "archivo"
	default:
		return "default"
	}
}

// Resolve devuelve el valor efectivo de una clave aplicando la precedencia env > archivo > default.
func Resolve(k Key) string {
	v, _ := ResolveWithSource(k)
	return v
}

// ResolveWithSource es como Resolve pero además indica de dónde salió el valor. Lee el entorno en
// vivo y el archivo del directorio de datos actual; no cachea, para respetar cambios de
// KANDEL_DATA_DIR entre llamadas (importa en tests) sin coste relevante (archivo pequeño).
func ResolveWithSource(k Key) (string, Source) {
	if v := strings.TrimSpace(os.Getenv(k.Env)); v != "" {
		return v, SourceEnv
	}
	if dir, err := DefaultDir(); err == nil {
		if v := strings.TrimSpace(Get(dir, k.File)); v != "" {
			return v, SourceFile
		}
	}
	return k.Default, SourceDefault
}

// truthy interpreta un valor de config como booleano permisivo: "1", "true", "yes" u "on" (en
// cualquier caja) son verdaderos; todo lo demás (incluido vacío) es falso.
func truthy(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// SyncConfigured indica si el sync tiene destino: URL del hub + token definidos. Sin ambos, no hay a
// dónde sincronizar (ni manual ni automático).
func SyncConfigured() bool {
	return Resolve(SyncURL) != "" && Resolve(SyncToken) != ""
}

// ValidateSyncURL verifica que la URL del hub de sincronización use HTTPS en hosts remotos.
// Solo se permite HTTP plano en direcciones loopback (localhost, 127.0.0.1, ::1) para evitar
// filtrar el sync_token en texto plano.
func ValidateSyncURL(raw string) error {
	return validateSecureURL("de sync", SyncURL.File, raw)
}

// Modos del hub reconocidos por sync_hub_mode y por `serve --sync-hub --mode`.
const (
	HubModeRelay  = "relay"
	HubModeBackup = "backup"
)

// ParseHubMode normaliza el modo del hub y rechaza uno desconocido.
func ParseHubMode(raw string) (string, error) {
	switch mode := strings.ToLower(strings.TrimSpace(raw)); mode {
	case HubModeRelay, HubModeBackup:
		return mode, nil
	default:
		return "", fmt.Errorf("modo del hub desconocido %q: usa %s o %s", raw, HubModeRelay, HubModeBackup)
	}
}

// HubBackupDir devuelve, como ruta absoluta, la carpeta de las copias con fecha del hub.
func HubBackupDir() (string, error) {
	dir := Resolve(SyncHubBackupDir)
	if dir == "" {
		data, err := DefaultDir()
		if err != nil {
			return "", err
		}
		dir = filepath.Join(data, "hub-backups")
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", fmt.Errorf("%s inválida %q: %w", SyncHubBackupDir.File, dir, err)
	}
	return abs, nil
}

// ParseHubBackupInterval interpreta sync_hub_backup_interval; 0 desactiva las copias automáticas.
func ParseHubBackupInterval(raw string) (time.Duration, error) {
	d, err := time.ParseDuration(strings.TrimSpace(raw))
	if err != nil || d < 0 {
		return 0, fmt.Errorf("%s inválido %q: usa una duración como 24h, o 0 para desactivar las copias",
			SyncHubBackupInterval.File, raw)
	}
	return d, nil
}

// ParseHubBackupKeep interpreta sync_hub_backup_keep. Exige al menos 1: con 0 se borraría la copia
// recién hecha.
func ParseHubBackupKeep(raw string) (int, error) {
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n < 1 {
		return 0, fmt.Errorf("%s inválido %q: usa un número entero de 1 o más", SyncHubBackupKeep.File, raw)
	}
	return n, nil
}

// Proveedores de embeddings reconocidos por embed_provider.
const (
	ProviderOllama = "ollama"
	ProviderOpenAI = "openai"
)

// ValidateEmbedProvider verifica que embed_provider sea un proveedor conocido.
func ValidateEmbedProvider(raw string) error {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case ProviderOllama, ProviderOpenAI:
		return nil
	default:
		return fmt.Errorf("embed_provider desconocido %q: usa %s u %s", raw, ProviderOllama, ProviderOpenAI)
	}
}

// ValidateEmbedBaseURL verifica la URL del proveedor de embeddings openai con la misma regla que
// sync_url: HTTPS en hosts remotos, para no mandar embed_api_key en texto plano.
func ValidateEmbedBaseURL(raw string) error {
	return validateSecureURL("del proveedor de embeddings", EmbedBaseURL.File, raw)
}

// validateSecureURL exige https:// salvo en direcciones loopback (localhost, 127.0.0.1, ::1),
// donde se permite http:// porque el tráfico no sale de la máquina. what describe la URL en los
// mensajes y key es la clave de config que la contiene.
func validateSecureURL(what, key, raw string) error {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return fmt.Errorf("url %s vacía", what)
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return fmt.Errorf("url %s inválida %q: %w", what, raw, err)
	}
	host := u.Hostname()
	if host == "" {
		return fmt.Errorf("url %s sin host %q", what, raw)
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return nil
	case "http":
		if strings.EqualFold(host, "localhost") {
			return nil
		}
		if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
			return nil
		}
		return fmt.Errorf("%s insegura %q: usa https:// para hosts remotos (http:// solo se permite en localhost/127.0.0.1/::1)", key, raw)
	default:
		return fmt.Errorf("esquema inválido en %s %q: usa https:// (o http:// en localhost)", key, raw)
	}
}

// AutoSyncEnabled indica si los disparadores automáticos de sync están activos: sync_auto en verdadero
// Y el sync configurado (URL + token). Lo consultan los hooks (push al cerrar, pull al iniciar) y el
// timer del daemon antes de disparar nada.
func AutoSyncEnabled() bool {
	return truthy(Resolve(SyncAuto)) && SyncConfigured()
}

// ReviewAutoEnabled indica si el inicio de sesión debe pedir la revisión de memorias.
func ReviewAutoEnabled() bool { return truthy(Resolve(ReviewEnabled)) }

// ProjectMismatchHidden indica si el aviso de discrepancia de nombre de proyecto (entre el nombre del
// remoto git y el nombre de la carpeta raíz) fue ocultado por el usuario, ya sea globalmente ("off",
// "false", "0") o para ese proyecto/carpeta en particular (en lista separada por comas). Por defecto
// devuelve false (el aviso se muestra siempre en cada inicio de sesión).
func ProjectMismatchHidden(project, dirName string) bool {
	raw := strings.ToLower(strings.TrimSpace(Resolve(ProjectMismatchWarn)))
	if raw == "" || truthy(raw) {
		return false
	}
	if raw == "off" || raw == "false" || raw == "0" || raw == "no" {
		return true
	}
	projNorm := strings.ToLower(strings.TrimSpace(project))
	dirNorm := strings.ToLower(strings.TrimSpace(dirName))
	for _, item := range strings.Split(raw, ",") {
		item = strings.ToLower(strings.TrimSpace(item))
		if item == "" {
			continue
		}
		if item == projNorm || item == dirNorm || item == dirNorm+"->"+projNorm || item == projNorm+":"+dirNorm {
			return true
		}
	}
	return false
}

// KeyByFile busca una clave conocida por su nombre de archivo (p. ej. "agent_cli"). Lo usa
// `kandel config get/set` para validar que la clave existe antes de tocarla.
func KeyByFile(fileKey string) (Key, bool) {
	fileKey = strings.TrimSpace(fileKey)
	for _, k := range Keys {
		if k.File == fileKey {
			return k, true
		}
	}
	return Key{}, false
}

// Agents devuelve el conjunto de agentes instalados (installed_agents) del directorio dado, ordenado
// y sin duplicados ni vacíos.
func Agents(dir string) []string {
	return splitAgents(Get(dir, InstalledAgents.File))
}

// splitAgents normaliza una lista separada por comas a un conjunto ordenado sin duplicados ni vacíos.
func splitAgents(raw string) []string {
	seen := map[string]bool{}
	var out []string
	for _, p := range strings.Split(raw, ",") {
		p = strings.TrimSpace(p)
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// AddAgent añade un agente al conjunto installed_agents (idempotente). No cambia el agente activo.
func AddAgent(dir, agent string) error {
	if strings.TrimSpace(agent) == "" {
		return nil
	}
	set := splitAgents(Get(dir, InstalledAgents.File) + "," + agent)
	return Save(dir, map[string]string{InstalledAgents.File: strings.Join(set, ",")})
}

// RemoveAgent quita un agente del conjunto installed_agents (idempotente).
func RemoveAgent(dir, agent string) error {
	agent = strings.TrimSpace(agent)
	var kept []string
	for _, a := range Agents(dir) {
		if a != agent {
			kept = append(kept, a)
		}
	}
	return Save(dir, map[string]string{InstalledAgents.File: strings.Join(kept, ",")})
}

// Load lee el archivo de configuración del directorio dado y devuelve sus pares clave=valor. Un
// archivo ausente NO es un error: devuelve un mapa vacío (el config es opcional).
func Load(dir string) (map[string]string, error) {
	path := filepath.Join(dir, configFileName)
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return map[string]string{}, nil
		}
		return nil, fmt.Errorf("abrir config %q: %w", path, err)
	}
	defer f.Close()

	kv := map[string]string{}
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue // línea sin '=': se ignora en vez de fallar
		}
		kv[strings.TrimSpace(key)] = strings.TrimSpace(value)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("leer config %q: %w", path, err)
	}
	return kv, nil
}

// Get carga el config del directorio dado y devuelve el valor de la clave (vacío si no existe o si
// el archivo no está). Conveniencia para resolver una sola clave por su nombre de archivo.
func Get(dir, fileKey string) string {
	kv, err := Load(dir)
	if err != nil {
		return ""
	}
	return kv[fileKey]
}

// Save fusiona los pares dados en el config del directorio (creando el directorio y el archivo si
// faltan) y lo reescribe. Si el archivo aún no existía, se genera autodocumentado (todas las claves
// conocidas comentadas con su default) y encima se aplican los valores dados. Las claves ya presentes
// se sobreescriben; las demás se conservan. No borra claves.
func Save(dir string, updates map[string]string) error {
	existing, err := Load(dir)
	if err != nil {
		return err
	}
	for k, v := range updates {
		existing[strings.TrimSpace(k)] = strings.TrimSpace(v)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("crear directorio de datos %q: %w", dir, err)
	}
	path := filepath.Join(dir, configFileName)
	if err := os.WriteFile(path, []byte(Render(existing)), 0o644); err != nil {
		return fmt.Errorf("escribir config %q: %w", path, err)
	}
	return nil
}

// EnsureFile escribe el archivo autodocumentado si aún no existe (sin ningún valor activo: todas las
// claves comentadas). Si ya existe, no lo toca. Devuelve true si lo creó. Lo usa el instalador para
// garantizar que el archivo siempre exista y sea descubrible.
func EnsureFile(dir string) (bool, error) {
	path := filepath.Join(dir, configFileName)
	if _, err := os.Stat(path); err == nil {
		return false, nil // ya existe: no se pisa
	} else if !os.IsNotExist(err) {
		return false, fmt.Errorf("comprobar config %q: %w", path, err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return false, fmt.Errorf("crear directorio de datos %q: %w", dir, err)
	}
	if err := os.WriteFile(path, []byte(Render(nil)), 0o644); err != nil {
		return false, fmt.Errorf("escribir config %q: %w", path, err)
	}
	return true, nil
}

// Render produce el contenido del archivo autodocumentado. Para cada clave conocida emite una línea
// de comentario con su descripción y una línea con la clave: activa (sin '#') si active la fija, o
// comentada con su default si no. Los valores activos que no correspondan a ninguna clave conocida
// se emiten al final (para no perder ajustes de una versión futura). active puede ser nil.
func Render(active map[string]string) string {
	var b strings.Builder
	b.WriteString("# Configuración de kandel. Descomenta una línea para fijar un valor.\n")
	b.WriteString("# Precedencia: variable de entorno KANDEL_<CLAVE> > este archivo > default interno.\n")
	b.WriteString("# El directorio de datos (KANDEL_DATA_DIR) y el proyecto NO se configuran aquí:\n")
	b.WriteString("# el primero por entorno o flag; el segundo por flag o detección git del directorio.\n")

	known := map[string]bool{}
	for _, k := range Keys {
		known[k.File] = true
		fmt.Fprintf(&b, "\n# %s\n", k.Doc)
		if v, ok := active[k.File]; ok && strings.TrimSpace(v) != "" {
			fmt.Fprintf(&b, "%s=%s\n", k.File, strings.TrimSpace(v))
			continue
		}
		if k.Default != "" {
			fmt.Fprintf(&b, "# %s=%s\n", k.File, k.Default)
		} else {
			fmt.Fprintf(&b, "# %s=\n", k.File)
		}
	}

	// Claves activas desconocidas (p. ej. de una versión más nueva): se conservan al final.
	var extra []string
	for key := range active {
		if !known[key] {
			extra = append(extra, key)
		}
	}
	if len(extra) > 0 {
		sort.Strings(extra)
		b.WriteString("\n# (claves no reconocidas por esta versión, conservadas)\n")
		for _, key := range extra {
			fmt.Fprintf(&b, "%s=%s\n", key, strings.TrimSpace(active[key]))
		}
	}
	return b.String()
}

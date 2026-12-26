// Package hub es el servidor de sincronización (change-feed) del lado servidor: un keyed store
// genérico y sin lógica de dominio. NO corre lógica kandel (ni embeddings, ni juez de conflictos, ni
// reglas de dominio): solo guarda una fila por (namespace, token, key), la ordena con una secuencia
// monótona (server_seq) y arbitra por LWW sobre updated_at al recibir. El mismo hub sirve a cualquier
// namespace (memory, skills, …); por eso el payload es opaco (no lo interpreta).
//
// El hub corre en el mismo binario kandel (modo `kandel serve --sync-hub`), pero es un proceso
// aparte del daemon local: el daemon es el lado CLIENTE del sync (ver internal/adapter/httpsync).
package hub

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	// DefaultPageLimit es cuántas filas sirve el hub por página de pull si el cliente no pide otra
	// cantidad. Acota el tamaño de cada respuesta: un arranque en frío con miles de memorias se baja
	// en varias páginas en vez de una respuesta gigante.
	DefaultPageLimit = 500
	// MaxPageLimit es el tope de filas por página aunque el cliente pida más.
	MaxPageLimit = 2000
	// DefaultMaxBodyBytes es el tamaño máximo del cuerpo de un push. El cliente sube lotes de hasta
	// 500 memorias; 32 MiB deja holgura de sobra y corta un cuerpo abusivo antes de leerlo entero.
	DefaultMaxBodyBytes = 32 << 20
	// maxKeyLen acota la longitud de una key (sync_id). Un UUID ocupa 36; 256 es holgado.
	maxKeyLen = 256
)

// Change es una fila del change-feed tal como la ve el hub. El payload es opaco: el hub no lo
// interpreta. Op se guarda sin validar (el hub no conoce el dominio); upsert y delete (tombstone) se
// tratan igual: ambos son filas que se guardan y se sirven.
type Change struct {
	Key       string
	Op        string
	Payload   []byte
	UpdatedAt time.Time // árbitro de LWW
	Project   string
}

// Page es una página del change-feed servida por Since.
type Page struct {
	Changes []Change
	// Cursor es el mayor server_seq servido (o el cursor de entrada si no hubo filas nuevas).
	Cursor int64
	// More indica que quedan filas por servir tras Cursor (el cliente debe pedir la siguiente página).
	More bool
	// Reset indica que el cursor del cliente estaba POR DELANTE del hub (el hub perdió su historial o el
	// cliente apunta a otro hub): la página se sirvió desde el principio (cursor 0).
	Reset bool
}

// Store es el almacén keyed del hub. Guarda una fila por (ns, token, key) con una secuencia monótona
// server_seq por (ns, token). Las implementaciones deben serializar las escrituras por (ns, token)
// para que el bump de server_seq sea consistente.
type Store interface {
	// ID identifica este almacén. Se conserva mientras se conserve su historial y es distinto en
	// cualquier otra base: así el cliente sabe si su cursor pertenece a este hub.
	ID() string
	// Apply aplica un lote de filas con LWW por UpdatedAt: cada fila reemplaza a la guardada solo si
	// es estrictamente más nueva, y en ese caso bumpea server_seq. Filas más viejas o iguales se
	// ignoran.
	Apply(ctx context.Context, ns, token string, changes []Change) error
	// Since devuelve hasta limit filas con server_seq > cursor (en orden). Si cursor supera el mayor
	// server_seq guardado (hub reiniciado o de otro origen), sirve desde 0 y marca Reset.
	Since(ctx context.Context, ns, token string, cursor int64, limit int) (Page, error)
}

// NewID genera un hub_id: 128 bits aleatorios en hexadecimal. Lo usan los dos almacenes.
func NewID() string {
	raw := make([]byte, 16)
	_, _ = rand.Read(raw) // desde Go 1.24 no devuelve error: si no hay aleatoriedad, aborta el proceso
	return hex.EncodeToString(raw)
}

// handlerOptions recoge los ajustes opcionales del Handler. El paquete hub NO lee config a propósito
// (es un store genérico sin lógica de dominio); los ajustes los inyecta el servidor (serveHub).
type handlerOptions struct {
	ratePerMinute int
	rateBurst     int
	maxBodyBytes  int64
	logf          func(format string, args ...any)
	mode          string
}

// Option configura el Handler.
type Option func(*handlerOptions)

// WithRateLimit activa el rate limit por IP: hasta perMinute peticiones por minuto con ráfagas de hasta
// burst. perMinute <= 0 lo desactiva (sin límite). burst <= 0 usa perMinute como ráfaga.
func WithRateLimit(perMinute, burst int) Option {
	return func(o *handlerOptions) {
		o.ratePerMinute = perMinute
		o.rateBurst = burst
	}
}

// WithMaxBodyBytes fija el tamaño máximo del cuerpo de un push. n <= 0 usa DefaultMaxBodyBytes.
func WithMaxBodyBytes(n int64) Option {
	return func(o *handlerOptions) { o.maxBodyBytes = n }
}

// WithLogger fija dónde se registran los errores internos (que NO se devuelven al cliente). nil usa
// log.Printf.
func WithLogger(logf func(format string, args ...any)) Option {
	return func(o *handlerOptions) { o.logf = logf }
}

// WithMode hace que /healthz informe el modo del hub. Va sin autenticación, así que debe ser solo el
// nombre del modo. Vacío no informa nada.
func WithMode(mode string) Option {
	return func(o *handlerOptions) { o.mode = mode }
}

// Handler construye el enrutador del hub. Rutas namespaced con token en la ruta y como Bearer, más un
// GET /healthz sin autenticación para comprobaciones de vida (proxy, systemd, `kandel sync status`).
// Con WithRateLimit, envuelve el enrutador en un limitador por IP (defensa en profundidad contra fuerza
// bruta sobre el token).
func Handler(store Store, opts ...Option) http.Handler {
	o := handlerOptions{maxBodyBytes: DefaultMaxBodyBytes, logf: log.Printf}
	for _, opt := range opts {
		opt(&o)
	}
	if o.maxBodyBytes <= 0 {
		o.maxBodyBytes = DefaultMaxBodyBytes
	}
	if o.logf == nil {
		o.logf = log.Printf
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", handleHealth(o.mode))
	mux.HandleFunc("POST /{ns}/{token}/changes", handleApply(store, o))
	mux.HandleFunc("GET /{ns}/{token}/changes", handleSince(store, o))

	var h http.Handler = mux
	if o.ratePerMinute > 0 {
		burst := o.rateBurst
		if burst <= 0 {
			burst = o.ratePerMinute
		}
		h = newRateLimiter(o.ratePerMinute, burst, nil).middleware(h)
	}
	return h
}

// wireChange es la forma de red de una fila. DEBE coincidir con la del cliente
// (internal/adapter/httpsync): el payload viaja como JSON embebido, no como base64.
type wireChange struct {
	Key       string          `json:"key"`
	Op        string          `json:"op"`
	Payload   json.RawMessage `json:"payload"`
	UpdatedAt time.Time       `json:"updated_at"`
	Project   string          `json:"project,omitempty"`
}

type applyRequest struct {
	Changes []wireChange `json:"changes"`
}

type sinceResponse struct {
	Changes []wireChange `json:"changes"`
	Cursor  int64        `json:"cursor"`
	// More y Reset son aditivos: un cliente viejo los ignora y sigue funcionando (el cursor avanza
	// igual página a página entre syncs).
	More  bool `json:"more,omitempty"`
	Reset bool `json:"reset,omitempty"`
	// HubID es el identificador del almacén que sirvió la página.
	HubID string `json:"hub_id,omitempty"`
}

// handleHealth responde 200 sin tocar el store ni pedir token: solo confirma que el proceso está vivo
// y, si se conoce, en qué modo corre.
func handleHealth(mode string) http.HandlerFunc {
	body := map[string]string{"status": "ok"}
	if mode != "" {
		body["mode"] = mode
	}
	return func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, body)
	}
}

// handleApply recibe un lote de filas (POST .../changes) y las aplica con LWW.
func handleApply(store Store, o handlerOptions) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ns, token, ok := route(w, r)
		if !ok {
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, o.maxBodyBytes)
		var req applyRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			var tooBig *http.MaxBytesError
			if errors.As(err, &tooBig) {
				writeError(w, http.StatusRequestEntityTooLarge,
					fmt.Sprintf("cuerpo demasiado grande (máximo %d bytes): sube en lotes más chicos", tooBig.Limit))
				return
			}
			writeError(w, http.StatusBadRequest, "cuerpo JSON inválido: "+err.Error())
			return
		}
		changes := make([]Change, len(req.Changes))
		for i, wc := range req.Changes {
			if err := validateChange(wc); err != nil {
				writeError(w, http.StatusBadRequest, fmt.Sprintf("fila %d inválida: %v", i, err))
				return
			}
			changes[i] = Change{
				Key:       wc.Key,
				Op:        wc.Op,
				Payload:   []byte(wc.Payload),
				UpdatedAt: wc.UpdatedAt,
				Project:   wc.Project,
			}
		}
		if err := store.Apply(r.Context(), ns, token, changes); err != nil {
			internalError(w, o, "apply", err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "received": len(changes), "hub_id": store.ID()})
	}
}

// validateChange rechaza filas que el store no puede guardar o que romperían el LWW: sin key, sin op,
// sin updated_at (el cero de time.Time perdería siempre y además no es un reloj real) o sin payload.
// No valida el CONTENIDO del payload: el hub no conoce el dominio.
func validateChange(wc wireChange) error {
	switch {
	case strings.TrimSpace(wc.Key) == "":
		return errors.New("key vacía")
	case len(wc.Key) > maxKeyLen:
		return fmt.Errorf("key demasiado larga (%d > %d)", len(wc.Key), maxKeyLen)
	case strings.TrimSpace(wc.Op) == "":
		return errors.New("op vacía")
	case wc.UpdatedAt.IsZero():
		return errors.New("updated_at ausente")
	case len(wc.Payload) == 0 || string(wc.Payload) == "null":
		return errors.New("payload ausente")
	}
	return nil
}

// handleSince sirve una página de filas con server_seq > cursor (GET .../changes?since=&limit=&hub_id=).
// Si el cliente dice conocer otro hub_id, su cursor no es de este almacén: se sirve desde 0 con reset.
func handleSince(store Store, o handlerOptions) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ns, token, ok := route(w, r)
		if !ok {
			return
		}
		q := r.URL.Query()
		var cursor int64
		if raw := q.Get("since"); raw != "" {
			c, err := strconv.ParseInt(raw, 10, 64)
			if err != nil || c < 0 {
				writeError(w, http.StatusBadRequest, "parámetro since inválido: debe ser un entero >= 0")
				return
			}
			cursor = c
		}
		limit := DefaultPageLimit
		if raw := q.Get("limit"); raw != "" {
			n, err := strconv.Atoi(raw)
			if err != nil || n <= 0 {
				writeError(w, http.StatusBadRequest, "parámetro limit inválido: debe ser un entero > 0")
				return
			}
			limit = min(n, MaxPageLimit)
		}
		// Sin hub_id (cliente antiguo) solo queda la detección por cursor que hace el Store.
		known := q.Get("hub_id")
		foreign := known != "" && known != store.ID()
		if foreign {
			cursor = 0
		}
		page, err := store.Since(r.Context(), ns, token, cursor, limit)
		if err != nil {
			internalError(w, o, "since", err)
			return
		}
		resp := sinceResponse{
			Changes: make([]wireChange, len(page.Changes)),
			Cursor:  page.Cursor,
			More:    page.More,
			Reset:   page.Reset || foreign,
			HubID:   store.ID(),
		}
		for i, ch := range page.Changes {
			resp.Changes[i] = wireChange{
				Key:       ch.Key,
				Op:        ch.Op,
				Payload:   json.RawMessage(ch.Payload),
				UpdatedAt: ch.UpdatedAt,
				Project:   ch.Project,
			}
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

// route extrae ns y token de la ruta y valida el Bearer. El token de la ruta es el único control de
// acceso: debe coincidir con el Bearer (comparación de tiempo constante). ns/token vacíos o auth
// inválida → responde y devuelve ok=false.
func route(w http.ResponseWriter, r *http.Request) (ns, token string, ok bool) {
	ns = r.PathValue("ns")
	token = r.PathValue("token")
	if ns == "" || token == "" {
		writeError(w, http.StatusBadRequest, "namespace o token vacío")
		return "", "", false
	}
	if !bearerMatches(r, token) {
		writeError(w, http.StatusUnauthorized, "token inválido")
		return "", "", false
	}
	return ns, token, true
}

// bearerMatches indica si el header Authorization: Bearer coincide con el token esperado, en tiempo
// constante para no filtrar el token por temporización.
func bearerMatches(r *http.Request, token string) bool {
	const prefix = "Bearer "
	h := r.Header.Get("Authorization")
	if !strings.HasPrefix(h, prefix) {
		return false
	}
	got := strings.TrimPrefix(h, prefix)
	return subtle.ConstantTimeCompare([]byte(got), []byte(token)) == 1
}

// internalError registra el detalle en el log del servidor y responde un 500 genérico: el detalle de
// la base (rutas, SQL) no debe viajar al cliente.
func internalError(w http.ResponseWriter, o handlerOptions, op string, err error) {
	o.logf("hub: error interno en %s: %v", op, err)
	writeError(w, http.StatusInternalServerError, "error interno del hub (ver log del servidor)")
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

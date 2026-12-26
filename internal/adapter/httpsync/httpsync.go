// Package httpsync implementa ports.SyncClient sobre HTTP: es el transporte del sync por change-feed
// contra el hub. Mantiene el binario puro-Go (CGO=0) y sin estado de dominio: solo serializa filas y
// habla con el hub por JSON. El hub es genérico (namespaced), así que el mismo cliente sirve para
// memory, skills, etc. cambiando el argumento ns.
package httpsync

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/javierv-dev/kandel/internal/domain"
	"github.com/javierv-dev/kandel/internal/ports"
)

// Client habla con el hub por HTTP. Solo guarda el host y el cliente HTTP: el token/namespace viaja
// por llamada como el argumento target (identifica el slot del hub y autentica como Bearer), de modo
// que un mismo Client puede servir a varios targets si hiciera falta.
type Client struct {
	host   string
	client *http.Client
}

var _ ports.SyncClient = (*Client)(nil)

// Option configura un Client opcionalmente.
type Option func(*Client)

// WithHTTPClient inyecta un cliente HTTP propio (útil en tests o para ajustar el timeout).
func WithHTTPClient(c *http.Client) Option {
	return func(cl *Client) { cl.client = c }
}

// NewClient crea el cliente contra el host dado (p. ej. http://localhost:8766 o
// https://hub.ejemplo.com). host vacío deja un cliente que fallará al llamar: la configuración decide
// si el sync está habilitado, no este constructor.
func NewClient(host string, opts ...Option) *Client {
	c := &Client{
		host:   strings.TrimRight(strings.TrimSpace(host), "/"),
		client: &http.Client{Timeout: 30 * time.Second},
	}
	for _, opt := range opts {
		opt(c)
	}
	return c
}

// ValidateHubURL verifica que la URL del hub use transporte cifrado (https://) para hosts remotos.
// Solo se permite http:// sin TLS en direcciones loopback (localhost, 127.0.0.1, ::1) para evitar
// exponer el sync_token en texto plano por la red.
func ValidateHubURL(raw string) error {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return fmt.Errorf("httpsync: url del hub vacía")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return fmt.Errorf("httpsync: url del hub inválida %q: %w", raw, err)
	}
	host := u.Hostname()
	if host == "" {
		return fmt.Errorf("httpsync: url del hub sin host %q", raw)
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return nil
	case "http":
		if isLoopbackHost(host) {
			return nil
		}
		return fmt.Errorf("httpsync: transporte inseguro %q: usa https:// para hosts remotos (http:// solo se permite en localhost/127.0.0.1/::1)", raw)
	default:
		return fmt.Errorf("httpsync: esquema inválido en %q: usa https:// (o http:// en localhost)", raw)
	}
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// wireChange es la representación de red de ports.Change. El payload viaja como JSON embebido
// (json.RawMessage), no como base64: el hub lo guarda opaco pero legible.
type wireChange struct {
	Key       string          `json:"key"`
	Op        string          `json:"op"`
	Payload   json.RawMessage `json:"payload"`
	UpdatedAt time.Time       `json:"updated_at"`
	Project   string          `json:"project,omitempty"`
}

// pushRequest es el cuerpo de POST .../changes.
type pushRequest struct {
	Changes []wireChange `json:"changes"`
}

// pullResponse es el cuerpo de la respuesta de GET .../changes.
type pullResponse struct {
	Changes []wireChange `json:"changes"`
	Cursor  int64        `json:"cursor"`
	More    bool         `json:"more,omitempty"`  // quedan filas: pedir la siguiente página
	Reset   bool         `json:"reset,omitempty"` // el hub sirvió desde 0
	HubID   string       `json:"hub_id,omitempty"`
}

// pushResponse es el cuerpo de la respuesta de POST .../changes (solo lo que el cliente usa).
type pushResponse struct {
	HubID string `json:"hub_id"`
}

// Push envía las filas cambiadas al hub. Un lote vacío no viaja (no-op): el servicio ya filtra por la
// cola, pero lo defendemos aquí para no gastar un viaje de red. Valida antes el transporte para no
// exponer nunca el token por HTTP sin cifrar fuera de loopback.
func (c *Client) Push(ctx context.Context, ns, target string, changes []ports.Change) (string, error) {
	if err := ValidateHubURL(c.host); err != nil {
		return "", err
	}
	if len(changes) == 0 {
		return "", nil
	}
	body := pushRequest{Changes: make([]wireChange, len(changes))}
	for i, ch := range changes {
		body.Changes[i] = wireChange{
			Key:       ch.Key,
			Op:        string(ch.Op),
			Payload:   json.RawMessage(ch.Payload),
			UpdatedAt: ch.UpdatedAt,
			Project:   ch.Project,
		}
	}
	data, err := json.Marshal(body)
	if err != nil {
		return "", fmt.Errorf("httpsync: serializar push: %w", err)
	}

	endpoint := c.changesURL(ns, target)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(data))
	if err != nil {
		return "", fmt.Errorf("httpsync: construir push: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+target)

	resp, err := c.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("httpsync: llamar a %s: %w", c.host, withoutURL(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", statusError("push", resp)
	}
	// El 200 ya confirma la subida: un cuerpo ilegible solo deja el hub sin identificar, y sin
	// identificar no se da nada por publicado.
	var parsed pushResponse
	if err := json.NewDecoder(resp.Body).Decode(&parsed); err != nil {
		return "", nil
	}
	return parsed.HubID, nil
}

// pullPageLimit es cuántas filas pide el cliente por página. El hub puede servir menos (tiene su
// propio tope); el cliente sigue pidiendo mientras el hub indique que quedan más.
const pullPageLimit = 500

// maxPullPages corta un bucle de paginación que no avanza (hub defectuoso): con 500 filas por página
// son 5 millones de filas, muy por encima de cualquier memoria personal.
const maxPullPages = 10000

// Pull pide al hub las filas con server_seq > cursor y devuelve el nuevo cursor. Recorre todas las
// páginas que el hub sirva (more=true) en esta misma llamada, así un arranque en frío con miles de
// memorias baja completo sin respuestas gigantes. Cada página se pide con el hub_id de la anterior: si
// el hub cambia a media descarga, se sigue desde 0 en el nuevo (su cursor no sirve allí) y se marca
// Reset. Valida antes el transporte para no exponer nunca el token por HTTP sin cifrar fuera de
// loopback.
func (c *Client) Pull(ctx context.Context, ns, target string, cursor int64, hubID string) (ports.PullResponse, error) {
	if err := ValidateHubURL(c.host); err != nil {
		return ports.PullResponse{}, err
	}
	var out ports.PullResponse
	next, known := cursor, hubID
	for i := range maxPullPages {
		page, err := c.pullPage(ctx, ns, target, next, known)
		if err != nil {
			return ports.PullResponse{}, err
		}
		// Solo entre páginas: en la primera, un hub sin hub_id es un hub antiguo y decide el cursor.
		if i > 0 && page.HubID != known {
			out.Reset = true
			if !page.Reset && next > 0 {
				// Esta página se pidió con el cursor del hub anterior: se descarta y se vuelve a pedir.
				next, known = 0, page.HubID
				continue
			}
		}
		known = page.HubID
		for _, wc := range page.Changes {
			out.Changes = append(out.Changes, ports.Change{
				Key:       wc.Key,
				Op:        domain.SyncOp(wc.Op),
				Payload:   []byte(wc.Payload),
				UpdatedAt: wc.UpdatedAt,
				Project:   wc.Project,
			})
		}
		if page.Reset {
			// El hub sirvió desde 0: lo acumulado antes (si lo hubo) sigue siendo válido, y se continúa
			// desde el cursor que devolvió el hub.
			out.Reset = true
		} else if page.Cursor <= next && page.More {
			return ports.PullResponse{}, fmt.Errorf("httpsync: pull: el hub indicó más páginas sin avanzar el cursor (%d)", next)
		}
		next = page.Cursor
		if !page.More {
			out.Cursor, out.HubID = next, known
			return out, nil
		}
	}
	return ports.PullResponse{}, fmt.Errorf("httpsync: pull: demasiadas páginas (más de %d)", maxPullPages)
}

// pullPage pide una sola página de filas al hub.
func (c *Client) pullPage(ctx context.Context, ns, target string, cursor int64, hubID string) (pullResponse, error) {
	endpoint := c.changesURL(ns, target) + "?since=" + strconv.FormatInt(cursor, 10) +
		"&limit=" + strconv.Itoa(pullPageLimit)
	if hubID != "" {
		endpoint += "&hub_id=" + url.QueryEscape(hubID)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return pullResponse{}, fmt.Errorf("httpsync: construir pull: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+target)

	resp, err := c.client.Do(req)
	if err != nil {
		return pullResponse{}, fmt.Errorf("httpsync: llamar a %s: %w", c.host, withoutURL(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return pullResponse{}, statusError("pull", resp)
	}
	var parsed pullResponse
	if err := json.NewDecoder(resp.Body).Decode(&parsed); err != nil {
		return pullResponse{}, fmt.Errorf("httpsync: parsear pull: %w", err)
	}
	return parsed, nil
}

// Ping comprueba que el hub responde (GET /healthz, sin token). Sirve para diagnosticar la conexión
// (`kandel sync status`) sin tocar datos. Valida antes el transporte como Push/Pull. Devuelve el modo
// que informa el hub.
func (c *Client) Ping(ctx context.Context) (string, error) {
	if err := ValidateHubURL(c.host); err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.host+"/healthz", nil)
	if err != nil {
		return "", fmt.Errorf("httpsync: construir ping: %w", err)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("httpsync: llamar a %s: %w", c.host, withoutURL(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", statusError("ping", resp)
	}
	// El modo es informativo: un cuerpo que no se entiende no convierte en fallo un hub que responde.
	var health struct {
		Mode string `json:"mode"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1024)).Decode(&health); err != nil {
		return "", nil
	}
	return health.Mode, nil
}

// withoutURL quita la URL del error de net/http: la ruta lleva el token, y el error acaba en los
// registros y en la respuesta de mem_sync.
func withoutURL(err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return urlErr.Err
	}
	return err
}

// changesURL arma la ruta /{ns}/{target}/changes escapando el target (es un token, puede traer
// caracteres que rompan la ruta).
func (c *Client) changesURL(ns, target string) string {
	return c.host + "/" + url.PathEscape(ns) + "/" + url.PathEscape(target) + "/changes"
}

// statusError construye un error legible a partir de una respuesta no-200, incluyendo el cuerpo si lo
// hay (el hub suele mandar un mensaje de error en texto).
func statusError(op string, resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	msg := strings.TrimSpace(string(body))
	if msg == "" {
		return fmt.Errorf("httpsync: %s: respuesta %s del hub", op, resp.Status)
	}
	return fmt.Errorf("httpsync: %s: respuesta %s del hub: %s", op, resp.Status, msg)
}

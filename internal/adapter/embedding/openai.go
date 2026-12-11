package embedding

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/javierv-dev/kandel/internal/ports"
)

// OpenAI implementa ports.Embedder contra cualquier proveedor que exponga el endpoint
// POST {base}/embeddings con el formato de OpenAI: Cloudflare Workers AI, TokenRouter, OpenAI,
// OpenRouter y similares. Sirve para no depender de un Ollama local cuando la máquina no tiene
// memoria para cargar el modelo: el vector se calcula en el proveedor y kandel solo hace HTTP.
//
// El modelo sigue siendo contrato de datos: "@cf/qwen/qwen3-embedding-0.6b" y el
// "qwen3-embedding:0.6b" de Ollama son el mismo modelo base, pero se persisten con nombres
// distintos, así que cambiar de proveedor obliga a reindexar (`kandel embeddings backfill`).
type OpenAI struct {
	baseURL string
	apiKey  string
	model   string
	// dimensions es la dimensión pedida explícitamente por la config. Si es > 0 se envía en el
	// campo `dimensions` (modelos Matryoshka como gemini-embedding-001 o text-embedding-3-*);
	// si es 0 no se envía, porque hay proveedores que rechazan el campo en modelos de tamaño fijo.
	dimensions int
	// observed guarda la dimensión del último vector recibido, para que Dimensions() informe algo
	// útil cuando la config no la fijó.
	observed atomic.Int64
	client   *http.Client
}

var _ ports.Embedder = (*OpenAI)(nil)

// OpenAIOption configura un OpenAI opcionalmente.
type OpenAIOption func(*OpenAI)

// WithOpenAIHTTPClient permite inyectar un cliente HTTP propio (útil en tests).
func WithOpenAIHTTPClient(c *http.Client) OpenAIOption {
	return func(o *OpenAI) { o.client = c }
}

// NewOpenAI crea el embebedor. baseURL es la raíz de la API, sin el sufijo /embeddings (p. ej.
// "https://api.cloudflare.com/client/v4/accounts/<id>/ai/v1"). apiKey viaja como Bearer; vacío
// se permite para servidores locales sin autenticación. A diferencia de Ollama no hay modelo por
// defecto: cada proveedor nombra sus modelos a su manera, así que model es obligatorio.
// dimensions <= 0 = no pedir una dimensión concreta.
func NewOpenAI(baseURL, apiKey, model string, dimensions int, opts ...OpenAIOption) (*OpenAI, error) {
	o := &OpenAI{
		baseURL:    strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		apiKey:     strings.TrimSpace(apiKey),
		model:      strings.TrimSpace(model),
		dimensions: dimensions,
		client:     &http.Client{Timeout: 30 * time.Second},
	}
	if o.baseURL == "" {
		return nil, errors.New("embebedor openai: falta embed_base_url")
	}
	if o.model == "" {
		return nil, errors.New("embebedor openai: falta embed_model")
	}
	if o.dimensions < 0 {
		o.dimensions = 0
	}
	for _, opt := range opts {
		opt(o)
	}
	return o, nil
}

// openAIRequest es el cuerpo de POST /embeddings.
type openAIRequest struct {
	Model          string   `json:"model"`
	Input          []string `json:"input"`
	EncodingFormat string   `json:"encoding_format"`
	Dimensions     int      `json:"dimensions,omitempty"`
}

// openAIResponse es la respuesta de /embeddings. Cada elemento trae su índice: el estándar no
// garantiza que vengan en el orden de entrada, así que se reordenan por `index`.
type openAIResponse struct {
	Data []struct {
		Index     int       `json:"index"`
		Embedding []float32 `json:"embedding"`
	} `json:"data"`
}

// Embed convierte un texto (lado DOCUMENTO, sin envolver) en un vector.
func (o *OpenAI) Embed(ctx context.Context, text string) ([]float32, error) {
	vectors, err := o.EmbedBatch(ctx, []string{text})
	if err != nil {
		return nil, err
	}
	return vectors[0], nil
}

// EmbedQuery convierte una consulta en un vector, con la misma regla de instrucción que el
// adaptador de Ollama: la familia qwen3-embedding la necesita para separar aciertos de ruido.
func (o *OpenAI) EmbedQuery(ctx context.Context, query string) ([]float32, error) {
	if !wantsQueryInstruct(o.model) {
		return o.Embed(ctx, query)
	}
	return o.Embed(ctx, queryInstruct+query)
}

// EmbedBatch convierte varios textos en sus vectores en una sola petición, preservando el orden
// de entrada. Con lista vacía devuelve una lista vacía sin llamar al proveedor.
func (o *OpenAI) EmbedBatch(ctx context.Context, texts []string) ([][]float32, error) {
	if len(texts) == 0 {
		return [][]float32{}, nil
	}
	body, err := json.Marshal(openAIRequest{
		Model:          o.model,
		Input:          texts,
		EncodingFormat: "float",
		Dimensions:     o.dimensions,
	})
	if err != nil {
		return nil, fmt.Errorf("openai: serializar petición: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, o.baseURL+"/embeddings", bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("openai: construir petición: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if o.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+o.apiKey)
	}

	resp, err := o.client.Do(req)
	if err != nil {
		// El error de net/http incluye la URL, pero no la clave (va en una cabecera).
		return nil, fmt.Errorf("openai: llamar al proveedor: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, statusError(resp)
	}

	var parsed openAIResponse
	if err := json.NewDecoder(resp.Body).Decode(&parsed); err != nil {
		return nil, fmt.Errorf("openai: parsear respuesta: %w", err)
	}
	if len(parsed.Data) != len(texts) {
		return nil, fmt.Errorf("openai: el modelo %q devolvió %d vectores para %d textos", o.model, len(parsed.Data), len(texts))
	}
	sort.SliceStable(parsed.Data, func(i, j int) bool { return parsed.Data[i].Index < parsed.Data[j].Index })
	out := make([][]float32, len(parsed.Data))
	for i, d := range parsed.Data {
		if d.Index != i {
			return nil, fmt.Errorf("openai: índices de la respuesta inconsistentes (esperado %d, llegó %d)", i, d.Index)
		}
		if len(d.Embedding) == 0 {
			return nil, fmt.Errorf("openai: el modelo %q devolvió un vector vacío (texto %d)", o.model, i)
		}
		out[i] = d.Embedding
	}
	o.observed.Store(int64(len(out[0])))
	return out, nil
}

// statusError traduce un estado HTTP de error en un mensaje que diga qué revisar. Adjunta un
// fragmento acotado del cuerpo, que es donde los proveedores explican el motivo.
func statusError(resp *http.Response) error {
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	detail := strings.TrimSpace(string(raw))
	if detail != "" {
		detail = ": " + detail
	}
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return fmt.Errorf("openai: credenciales rechazadas (%s); revisa embed_api_key y sus permisos%s", resp.Status, detail)
	case resp.StatusCode == http.StatusNotFound:
		return fmt.Errorf("openai: recurso no encontrado (%s); revisa embed_base_url y embed_model%s", resp.Status, detail)
	case resp.StatusCode == http.StatusTooManyRequests:
		return fmt.Errorf("openai: límite de cuota o de velocidad del proveedor (%s)%s", resp.Status, detail)
	case resp.StatusCode >= 500:
		return fmt.Errorf("openai: error del proveedor (%s)%s", resp.Status, detail)
	default:
		return fmt.Errorf("openai: respuesta %s del proveedor%s", resp.Status, detail)
	}
}

// Dimensions devuelve la dimensión pedida en la config o, si no se fijó, la del último vector
// recibido (0 si todavía no hubo ninguna petición).
func (o *OpenAI) Dimensions() int {
	if o.dimensions > 0 {
		return o.dimensions
	}
	return int(o.observed.Load())
}

// Model identifica el modelo; se persiste junto al vector.
func (o *OpenAI) Model() string { return o.model }

// Unavailable es un embebedor que siempre falla con el mismo error. Se usa cuando la
// configuración del proveedor es inválida: en vez de abortar el arranque (lo que rompería los
// hooks del agente en cada sesión), kandel sigue funcionando sin búsqueda semántica, las memorias
// se guardan sin vector hasta que se corrija la config, y `kandel doctor` muestra el motivo.
type Unavailable struct {
	model string
	err   error
}

var _ ports.Embedder = Unavailable{}

// NewUnavailable crea el embebedor inutilizable con el modelo configurado y el motivo.
func NewUnavailable(model string, err error) Unavailable {
	return Unavailable{model: model, err: err}
}

// Embed devuelve siempre el error de configuración.
func (u Unavailable) Embed(context.Context, string) ([]float32, error) { return nil, u.err }

// EmbedQuery devuelve siempre el error de configuración.
func (u Unavailable) EmbedQuery(context.Context, string) ([]float32, error) { return nil, u.err }

// EmbedBatch devuelve el error de configuración (o una lista vacía si no hay textos).
func (u Unavailable) EmbedBatch(_ context.Context, texts []string) ([][]float32, error) {
	if len(texts) == 0 {
		return [][]float32{}, nil
	}
	return nil, u.err
}

// Dimensions es 0: no hay vector posible.
func (Unavailable) Dimensions() int { return 0 }

// Model devuelve el modelo configurado.
func (u Unavailable) Model() string { return u.model }

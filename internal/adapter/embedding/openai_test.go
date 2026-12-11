package embedding

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// fakeOpenAI levanta un servidor que responde como /embeddings y guarda la última petición.
// reverse devuelve los vectores en orden inverso para probar el reordenamiento por índice.
func fakeOpenAI(t *testing.T, reverse bool, got *openAIRequest, auth *string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/embeddings" {
			t.Errorf("ruta inesperada: %s", r.URL.Path)
		}
		if auth != nil {
			*auth = r.Header.Get("Authorization")
		}
		raw, _ := io.ReadAll(r.Body)
		var req openAIRequest
		_ = json.Unmarshal(raw, &req)
		if got != nil {
			*got = req
		}
		type item struct {
			Index     int       `json:"index"`
			Embedding []float32 `json:"embedding"`
		}
		data := make([]item, len(req.Input))
		for i := range req.Input {
			data[i] = item{Index: i, Embedding: []float32{float32(i), 0.5}}
		}
		if reverse {
			for i, j := 0, len(data)-1; i < j; i, j = i+1, j-1 {
				data[i], data[j] = data[j], data[i]
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
}

func TestOpenAIEmbedBatchOrdersByIndex(t *testing.T) {
	var got openAIRequest
	var auth string
	server := fakeOpenAI(t, true, &got, &auth)
	defer server.Close()

	emb, err := NewOpenAI(server.URL+"/v1/", "clave-secreta", "@cf/baai/bge-m3", 0)
	if err != nil {
		t.Fatalf("NewOpenAI: %v", err)
	}
	vecs, err := emb.EmbedBatch(context.Background(), []string{"a", "b", "c"})
	if err != nil {
		t.Fatalf("EmbedBatch: %v", err)
	}
	for i, v := range vecs {
		if v[0] != float32(i) {
			t.Errorf("vector %d fuera de orden: %v", i, v)
		}
	}
	if auth != "Bearer clave-secreta" {
		t.Errorf("cabecera Authorization inesperada: %q", auth)
	}
	if got.Model != "@cf/baai/bge-m3" || got.EncodingFormat != "float" || got.Dimensions != 0 {
		t.Errorf("petición inesperada: %+v", got)
	}
	if emb.Dimensions() != 2 {
		t.Errorf("Dimensions debería reflejar el vector recibido: %d", emb.Dimensions())
	}
}

func TestOpenAISendsDimensionsOnlyWhenConfigured(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(raw), `"dimensions":768`) {
			t.Errorf("falta dimensions en la petición: %s", raw)
		}
		_, _ = w.Write([]byte(`{"data":[{"index":0,"embedding":[0.1]}]}`))
	}))
	defer server.Close()

	emb, _ := NewOpenAI(server.URL, "", "google/gemini-embedding-001", 768)
	if _, err := emb.Embed(context.Background(), "x"); err != nil {
		t.Fatalf("Embed: %v", err)
	}
	if emb.Dimensions() != 768 {
		t.Errorf("Dimensions = %d, esperado 768", emb.Dimensions())
	}

	// Sin dimensión configurada, el campo no debe viajar.
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if strings.Contains(string(raw), "dimensions") {
			t.Errorf("no debería enviarse dimensions: %s", raw)
		}
		if r.Header.Get("Authorization") != "" {
			t.Errorf("sin clave no debería enviarse Authorization")
		}
		_, _ = w.Write([]byte(`{"data":[{"index":0,"embedding":[0.1]}]}`))
	}))
	defer plain.Close()
	emb2, _ := NewOpenAI(plain.URL, "", "text-embedding-3-small", 0)
	if _, err := emb2.Embed(context.Background(), "x"); err != nil {
		t.Fatalf("Embed: %v", err)
	}
}

func TestOpenAIEmbedQueryInstruct(t *testing.T) {
	var got openAIRequest
	server := fakeOpenAI(t, false, &got, nil)
	defer server.Close()
	server.URL += "/v1"

	qwen, _ := NewOpenAI(server.URL, "k", "@cf/qwen/qwen3-embedding-0.6b", 0)
	if _, err := qwen.EmbedQuery(context.Background(), "una consulta"); err != nil {
		t.Fatalf("EmbedQuery: %v", err)
	}
	if got.Input[0] != queryInstruct+"una consulta" {
		t.Errorf("qwen3 debería recibir la instrucción; se mandó %q", got.Input[0])
	}

	bge, _ := NewOpenAI(server.URL, "k", "@cf/baai/bge-m3", 0)
	if _, err := bge.EmbedQuery(context.Background(), "una consulta"); err != nil {
		t.Fatalf("EmbedQuery: %v", err)
	}
	if got.Input[0] != "una consulta" {
		t.Errorf("bge-m3 no debería recibir instrucción; se mandó %q", got.Input[0])
	}
}

func TestOpenAIStatusErrors(t *testing.T) {
	cases := []struct {
		status int
		want   string
	}{
		{http.StatusUnauthorized, "embed_api_key"},
		{http.StatusForbidden, "embed_api_key"},
		{http.StatusNotFound, "embed_base_url"},
		{http.StatusTooManyRequests, "cuota"},
		{http.StatusBadGateway, "error del proveedor"},
		{http.StatusBadRequest, "400"},
	}
	for _, c := range cases {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(c.status)
			_, _ = w.Write([]byte(`{"error":"motivo del proveedor"}`))
		}))
		emb, _ := NewOpenAI(server.URL, "k", "m", 0)
		_, err := emb.Embed(context.Background(), "x")
		server.Close()
		if err == nil {
			t.Fatalf("estado %d: se esperaba error", c.status)
		}
		if !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), "motivo del proveedor") {
			t.Errorf("estado %d: mensaje poco útil: %v", c.status, err)
		}
		if strings.Contains(err.Error(), "Bearer") {
			t.Errorf("el error no debe filtrar la clave: %v", err)
		}
	}
}

func TestOpenAIRejectsMismatchedCount(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"data":[{"index":0,"embedding":[0.1]}]}`))
	}))
	defer server.Close()
	emb, _ := NewOpenAI(server.URL, "", "m", 0)
	if _, err := emb.EmbedBatch(context.Background(), []string{"a", "b"}); err == nil {
		t.Fatal("se esperaba error por número de vectores distinto")
	}
}

func TestNewOpenAIRequiresURLAndModel(t *testing.T) {
	if _, err := NewOpenAI("", "k", "m", 0); err == nil {
		t.Error("sin base URL debería fallar")
	}
	if _, err := NewOpenAI("https://x", "k", " ", 0); err == nil {
		t.Error("sin modelo debería fallar")
	}
}

func TestUnavailableAlwaysFails(t *testing.T) {
	cause := errors.New("config rota")
	u := NewUnavailable("m", cause)
	if _, err := u.Embed(context.Background(), "x"); !errors.Is(err, cause) {
		t.Errorf("Embed: %v", err)
	}
	if _, err := u.EmbedQuery(context.Background(), "x"); !errors.Is(err, cause) {
		t.Errorf("EmbedQuery: %v", err)
	}
	if v, err := u.EmbedBatch(context.Background(), nil); err != nil || len(v) != 0 {
		t.Errorf("EmbedBatch vacío: %v %v", v, err)
	}
	if u.Model() != "m" {
		t.Errorf("Model = %q", u.Model())
	}
}

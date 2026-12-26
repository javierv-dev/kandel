package httpsync

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/javierv-dev/kandel/internal/domain"
	"github.com/javierv-dev/kandel/internal/ports"
)

func TestPush(t *testing.T) {
	var gotPath, gotAuth string
	var gotBody pushRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &gotBody)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	cl := NewClient(server.URL)
	updated := time.Date(2026, 7, 7, 10, 0, 0, 0, time.UTC)
	changes := []ports.Change{
		{Key: "abc", Op: domain.SyncOpUpsert, Payload: []byte(`{"title":"hola"}`), UpdatedAt: updated, Project: "kandel"},
		{Key: "def", Op: domain.SyncOpDelete, Payload: []byte(`{}`), UpdatedAt: updated},
	}
	if _, err := cl.Push(context.Background(), "memory", "tok123", changes); err != nil {
		t.Fatalf("Push: %v", err)
	}

	if gotPath != "/memory/tok123/changes" {
		t.Errorf("ruta inesperada: %s", gotPath)
	}
	if gotAuth != "Bearer tok123" {
		t.Errorf("auth inesperada: %s", gotAuth)
	}
	if len(gotBody.Changes) != 2 {
		t.Fatalf("se esperaban 2 cambios, se obtuvo %d", len(gotBody.Changes))
	}
	if gotBody.Changes[0].Key != "abc" || gotBody.Changes[0].Op != "upsert" {
		t.Errorf("cambio 0 inesperado: %+v", gotBody.Changes[0])
	}
	// El payload viaja como JSON embebido, no como base64.
	if string(gotBody.Changes[0].Payload) != `{"title":"hola"}` {
		t.Errorf("payload no viajó como JSON embebido: %s", gotBody.Changes[0].Payload)
	}
	if gotBody.Changes[1].Op != "delete" {
		t.Errorf("op de borrado inesperada: %s", gotBody.Changes[1].Op)
	}
}

func TestPushEmptySkipsCall(t *testing.T) {
	called := false
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {
		called = true
	}))
	defer server.Close()

	cl := NewClient(server.URL)
	if _, err := cl.Push(context.Background(), "memory", "tok", nil); err != nil {
		t.Fatalf("Push vacío: %v", err)
	}
	if called {
		t.Error("un lote vacío no debe llamar al hub")
	}
}

func TestPull(t *testing.T) {
	var gotSince, gotAuth string
	updated := time.Date(2026, 7, 7, 10, 0, 0, 0, time.UTC)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotSince = r.URL.Query().Get("since")
		gotAuth = r.Header.Get("Authorization")
		_ = json.NewEncoder(w).Encode(pullResponse{
			Changes: []wireChange{
				{Key: "abc", Op: "upsert", Payload: json.RawMessage(`{"title":"hola"}`), UpdatedAt: updated, Project: "kandel"},
			},
			Cursor: 42,
		})
	}))
	defer server.Close()

	cl := NewClient(server.URL)
	res, err := cl.Pull(context.Background(), "memory", "tok123", 7, "")
	if err != nil {
		t.Fatalf("Pull: %v", err)
	}
	changes, cursor := res.Changes, res.Cursor
	if gotSince != "7" {
		t.Errorf("since inesperado: %s", gotSince)
	}
	if gotAuth != "Bearer tok123" {
		t.Errorf("auth inesperada: %s", gotAuth)
	}
	if cursor != 42 {
		t.Errorf("cursor inesperado: %d", cursor)
	}
	if len(changes) != 1 {
		t.Fatalf("se esperaba 1 cambio, se obtuvo %d", len(changes))
	}
	got := changes[0]
	if got.Key != "abc" || got.Op != domain.SyncOpUpsert || got.Project != "kandel" {
		t.Errorf("cambio inesperado: %+v", got)
	}
	if string(got.Payload) != `{"title":"hola"}` {
		t.Errorf("payload inesperado: %s", got.Payload)
	}
	if !got.UpdatedAt.Equal(updated) {
		t.Errorf("updated_at inesperado: %v", got.UpdatedAt)
	}
}

func TestPullColdStart(t *testing.T) {
	var gotSince string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotSince = r.URL.Query().Get("since")
		_ = json.NewEncoder(w).Encode(pullResponse{Changes: []wireChange{}, Cursor: 0})
	}))
	defer server.Close()

	cl := NewClient(server.URL)
	res, err := cl.Pull(context.Background(), "memory", "tok", 0, "")
	if err != nil {
		t.Fatalf("Pull: %v", err)
	}
	changes, cursor := res.Changes, res.Cursor
	if gotSince != "0" {
		t.Errorf("arranque en frío debe pedir since=0, pidió %s", gotSince)
	}
	if len(changes) != 0 || cursor != 0 {
		t.Errorf("respuesta vacía inesperada: %d cambios, cursor %d", len(changes), cursor)
	}
}

func TestPushServerError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte("token inválido"))
	}))
	defer server.Close()

	cl := NewClient(server.URL)
	_, err := cl.Push(context.Background(), "memory", "tok", []ports.Change{{Key: "x", Op: domain.SyncOpUpsert, Payload: []byte(`{}`)}})
	if err == nil {
		t.Fatal("un 401 debe propagarse como error")
	}
}

func TestPullServerError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()

	cl := NewClient(server.URL)
	if _, err := cl.Pull(context.Background(), "memory", "tok", 0, ""); err == nil {
		t.Error("un 500 debe propagarse como error")
	}
}

func TestPathEscapesTarget(t *testing.T) {
	var gotPath string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.EscapedPath()
		_ = json.NewEncoder(w).Encode(pullResponse{})
	}))
	defer server.Close()

	cl := NewClient(server.URL)
	if _, err := cl.Pull(context.Background(), "memory", "a/b token", 0, ""); err != nil {
		t.Fatalf("Pull: %v", err)
	}
	if gotPath != "/memory/a%2Fb%20token/changes" {
		t.Errorf("el target no se escapó en la ruta: %s", gotPath)
	}
}

func TestValidateHubURL(t *testing.T) {
	valid := []string{
		"https://hub.ejemplo.com",
		"https://hub.ejemplo.com:8766",
		"http://localhost:8766",
		"http://LOCALHOST:8766",
		"http://127.0.0.1:8766",
		"http://[::1]:8766",
	}
	for _, u := range valid {
		if err := ValidateHubURL(u); err != nil {
			t.Errorf("ValidateHubURL(%q) debía ser válida, devolvió: %v", u, err)
		}
	}

	invalid := []string{
		"",
		"   ",
		"http://midominio.com:8766",
		"http://192.168.1.50:8766",
		"http://10.0.0.5:8766",
		"ftp://hub.ejemplo.com:8766",
		"hub.ejemplo.com:8766",
	}
	for _, u := range invalid {
		if err := ValidateHubURL(u); err == nil {
			t.Errorf("ValidateHubURL(%q) debía rechazarse", u)
		}
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestPushPullRejectInsecureRemoteHTTP(t *testing.T) {
	called := false
	httpClient := &http.Client{
		Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
			called = true
			return nil, context.Canceled
		}),
	}
	cl := NewClient("http://midominio.com:8766", WithHTTPClient(httpClient))
	changes := []ports.Change{{Key: "abc", Op: domain.SyncOpUpsert, Payload: []byte(`{"title":"hola"}`)}}

	if _, err := cl.Push(context.Background(), "memory", "secreto", changes); err == nil || !strings.Contains(err.Error(), "https://") {
		t.Errorf("Push con http:// remoto debía fallar exigiendo https://, fue: %v", err)
	}
	if _, err := cl.Pull(context.Background(), "memory", "secreto", 0, ""); err == nil || !strings.Contains(err.Error(), "https://") {
		t.Errorf("Pull con http:// remoto debía fallar exigiendo https://, fue: %v", err)
	}
	if called {
		t.Fatal("ninguna petición HTTP debe salir si la URL remota no usa https://")
	}
}

func TestPushDevuelveElHubID(t *testing.T) {
	body := `{"status":"ok","received":1,"hub_id":"h1"}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, body)
	}))
	defer server.Close()
	cl := NewClient(server.URL)
	changes := []ports.Change{{Key: "x", Op: domain.SyncOpUpsert, Payload: []byte(`{}`)}}

	for _, tc := range []struct{ body, want string }{
		{body, "h1"},
		{`{"status":"ok","received":1}`, ""}, // hub antiguo
		{"", ""},
	} {
		body = tc.body
		got, err := cl.Push(context.Background(), "memory", "tok", changes)
		if err != nil || got != tc.want {
			t.Errorf("cuerpo %q: hub_id %q, %v; se esperaba %q", tc.body, got, err, tc.want)
		}
	}
}

// TestPullEntrePaginas comprueba con qué cursor y hub_id se pide cada página, también si el hub cambia
// a media descarga: un cursor nunca debe usarse contra otro hub.
func TestPullEntrePaginas(t *testing.T) {
	page := func(hubID, key string, cursor int64, more, reset bool) pullResponse {
		return pullResponse{
			Changes: []wireChange{{Key: key, Op: "upsert", Payload: json.RawMessage(`{}`)}},
			Cursor:  cursor, More: more, Reset: reset, HubID: hubID,
		}
	}
	for name, tc := range map[string]struct {
		stored  string
		pages   []pullResponse
		queries []string // since|hub_id de cada petición
		keys    string
		cursor  int64
		hubID   string
		reset   bool
	}{
		"mismo hub": {
			"A", []pullResponse{page("A", "1", 500, true, false), page("A", "2", 501, false, false)},
			[]string{"7|A", "500|A"}, "12", 501, "A", false,
		},
		"hub nuevo que ya sirve desde 0": {
			"A", []pullResponse{page("A", "1", 500, true, false), page("B", "2", 1, false, true)},
			[]string{"7|A", "500|A"}, "12", 1, "B", true,
		},
		"pasa a un hub antiguo": {
			"A", []pullResponse{page("A", "1", 500, true, false), page("", "x", 600, false, false), page("", "2", 3, false, false)},
			[]string{"7|A", "500|A", "0|"}, "12", 3, "", true,
		},
		"de hub antiguo a uno nuevo": {
			"", []pullResponse{page("", "1", 500, true, false), page("B", "x", 600, false, false), page("B", "2", 3, false, false)},
			[]string{"7|", "500|", "0|B"}, "12", 3, "B", true,
		},
		// En la primera página manda el cursor: un hub antiguo no es por sí solo un historial perdido.
		"hub antiguo desde el principio": {
			"A", []pullResponse{page("", "1", 9, false, false)},
			[]string{"7|A"}, "1", 9, "", false,
		},
	} {
		var queries []string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			q := r.URL.Query()
			queries = append(queries, q.Get("since")+"|"+q.Get("hub_id"))
			_ = json.NewEncoder(w).Encode(tc.pages[min(len(queries), len(tc.pages))-1])
		}))
		res, err := NewClient(server.URL).Pull(context.Background(), "memory", "tok", 7, tc.stored)
		server.Close()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		keys := ""
		for _, ch := range res.Changes {
			keys += ch.Key
		}
		if got := strings.Join(queries, " "); got != strings.Join(tc.queries, " ") {
			t.Errorf("%s: peticiones %q, se esperaban %q", name, got, strings.Join(tc.queries, " "))
		}
		if keys != tc.keys || res.Cursor != tc.cursor || res.HubID != tc.hubID || res.Reset != tc.reset {
			t.Errorf("%s: filas=%q cursor=%d hub=%q reset=%v", name, keys, res.Cursor, res.HubID, res.Reset)
		}
	}
}

// TestErrorDeRedNoMuestraElToken: con el hub apagado, el error va a los registros en cada intento.
func TestErrorDeRedNoMuestraElToken(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close()
	c := NewClient(srv.URL)
	const token = "secreto-de-prueba"
	_, pushErr := c.Push(context.Background(), "memory", token, []ports.Change{{Key: "a", Op: "upsert", Payload: []byte("{}"), UpdatedAt: time.Unix(1, 0)}})
	_, pullErr := c.Pull(context.Background(), "memory", token, 0, "")
	for name, err := range map[string]error{"push": pushErr, "pull": pullErr} {
		if err == nil || strings.Contains(err.Error(), token) || !strings.Contains(err.Error(), srv.URL) {
			t.Errorf("%s: el error debe nombrar el hub y no el token: %v", name, err)
		}
	}
}

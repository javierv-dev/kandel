package hub_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/javierv-dev/kandel/internal/adapter/httpsync"
	"github.com/javierv-dev/kandel/internal/adapter/sqlite"
	"github.com/javierv-dev/kandel/internal/domain"
	"github.com/javierv-dev/kandel/internal/hub"
	"github.com/javierv-dev/kandel/internal/ports"
)

// newHubServer levanta el hub con un store SQLite real y un cliente httpsync apuntando a él. Prueba el
// contrato de red completo cliente↔hub (misma serialización, mismas rutas), no solo cada mitad.
func newHubServer(t *testing.T) (*httpsync.Client, func()) {
	t.Helper()
	store, err := sqlite.OpenHubStore(context.Background(), filepath.Join(t.TempDir(), "hub.db"))
	if err != nil {
		t.Fatalf("OpenHubStore: %v", err)
	}
	srv := httptest.NewServer(hub.Handler(store))
	cleanup := func() {
		srv.Close()
		store.Close()
	}
	return httpsync.NewClient(srv.URL), cleanup
}

func change(key string, at time.Time, payload string) ports.Change {
	return ports.Change{Key: key, Op: domain.SyncOpUpsert, Payload: []byte(payload), UpdatedAt: at}
}

// push y pull acortan las llamadas de las pruebas que no miran el hub_id.
func push(ctx context.Context, cl *httpsync.Client, ns, token string, changes []ports.Change) error {
	_, err := cl.Push(ctx, ns, token, changes)
	return err
}

func pull(ctx context.Context, cl *httpsync.Client, ns, token string, cursor int64) ([]ports.Change, int64, error) {
	res, err := cl.Pull(ctx, ns, token, cursor, "")
	return res.Changes, res.Cursor, err
}

func TestEndToEndPushPullCursor(t *testing.T) {
	cl, cleanup := newHubServer(t)
	defer cleanup()
	ctx := context.Background()
	base := time.Date(2026, 7, 7, 10, 0, 0, 0, time.UTC)

	if err := push(ctx, cl, "memory", "tok", []ports.Change{change("a", base, `{"n":1}`), change("b", base, `{"n":2}`)}); err != nil {
		t.Fatalf("Push: %v", err)
	}
	changes, cursor, err := pull(ctx, cl, "memory", "tok", 0)
	if err != nil {
		t.Fatalf("Pull: %v", err)
	}
	if len(changes) != 2 || cursor != 2 {
		t.Fatalf("se esperaban 2 cambios cursor 2, vino %d cursor %d", len(changes), cursor)
	}
	// El payload sobrevive el viaje de ida y vuelta intacto.
	if string(changes[0].Payload) != `{"n":1}` {
		t.Errorf("payload alterado en el viaje: %s", changes[0].Payload)
	}

	// Pull incremental desde el cursor: nada nuevo.
	changes, cursor, err = pull(ctx, cl, "memory", "tok", cursor)
	if err != nil {
		t.Fatalf("Pull incremental: %v", err)
	}
	if len(changes) != 0 || cursor != 2 {
		t.Fatalf("pull incremental debe venir vacío cursor 2, vino %d cursor %d", len(changes), cursor)
	}

	// Un cambio más, otra máquina lo baja incremental.
	if err := push(ctx, cl, "memory", "tok", []ports.Change{change("c", base, `{"n":3}`)}); err != nil {
		t.Fatalf("Push c: %v", err)
	}
	changes, cursor, err = pull(ctx, cl, "memory", "tok", 2)
	if err != nil {
		t.Fatalf("Pull c: %v", err)
	}
	if len(changes) != 1 || changes[0].Key != "c" || cursor != 3 {
		t.Fatalf("pull desde 2 debe traer solo c cursor 3, vino %d cursor %d", len(changes), cursor)
	}
}

func TestEndToEndLWWConcurrente(t *testing.T) {
	cl, cleanup := newHubServer(t)
	defer cleanup()
	ctx := context.Background()
	t1 := time.Date(2026, 7, 7, 10, 0, 0, 0, time.UTC)
	t2 := t1.Add(time.Hour)

	// Máquina A escribe la versión más nueva; máquina B, la más vieja, después.
	if err := push(ctx, cl, "memory", "tok", []ports.Change{change("k", t2, `"A-nuevo"`)}); err != nil {
		t.Fatalf("Push A: %v", err)
	}
	if err := push(ctx, cl, "memory", "tok", []ports.Change{change("k", t1, `"B-viejo"`)}); err != nil {
		t.Fatalf("Push B: %v", err)
	}

	// Una tercera máquina baja el estado: gana la edición con updated_at mayor.
	changes, _, err := pull(ctx, cl, "memory", "tok", 0)
	if err != nil {
		t.Fatalf("Pull: %v", err)
	}
	if len(changes) != 1 || string(changes[0].Payload) != `"A-nuevo"` {
		t.Fatalf("debe ganar la edición más reciente (updated_at mayor): %+v", changes)
	}
	if !changes[0].UpdatedAt.Equal(t2) {
		t.Errorf("updated_at servido inesperado: %v", changes[0].UpdatedAt)
	}
}

func TestColdStartTraeEstadoActual(t *testing.T) {
	cl, cleanup := newHubServer(t)
	defer cleanup()
	ctx := context.Background()
	base := time.Date(2026, 7, 7, 10, 0, 0, 0, time.UTC)

	if err := push(ctx, cl, "memory", "tok", []ports.Change{change("a", base, `"x"`), change("b", base, `"y"`)}); err != nil {
		t.Fatalf("Push: %v", err)
	}
	// Máquina nueva con cursor=0 → estado actual completo (una fila por key viva).
	changes, cursor, err := pull(ctx, cl, "memory", "tok", 0)
	if err != nil {
		t.Fatalf("Pull frío: %v", err)
	}
	if len(changes) != 2 || cursor != 2 {
		t.Fatalf("arranque en frío debe traer el estado actual completo: %d cambios cursor %d", len(changes), cursor)
	}
}

func TestAuthRechazaTokenIncorrecto(t *testing.T) {
	store, err := sqlite.OpenHubStore(context.Background(), filepath.Join(t.TempDir(), "hub.db"))
	if err != nil {
		t.Fatalf("OpenHubStore: %v", err)
	}
	defer store.Close()
	srv := httptest.NewServer(hub.Handler(store))
	defer srv.Close()

	// Bearer que NO coincide con el token de la ruta → 401.
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/memory/tok/changes?since=0", nil)
	req.Header.Set("Authorization", "Bearer otro")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("un Bearer que no coincide debe dar 401, dio %d", resp.StatusCode)
	}

	// Sin header Authorization → 401.
	resp2, err := http.Get(srv.URL + "/memory/tok/changes?since=0")
	if err != nil {
		t.Fatalf("request sin auth: %v", err)
	}
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusUnauthorized {
		t.Errorf("sin Authorization debe dar 401, dio %d", resp2.StatusCode)
	}
}

func TestCuerpoInvalidoDa400(t *testing.T) {
	store, err := sqlite.OpenHubStore(context.Background(), filepath.Join(t.TempDir(), "hub.db"))
	if err != nil {
		t.Fatalf("OpenHubStore: %v", err)
	}
	defer store.Close()
	srv := httptest.NewServer(hub.Handler(store))
	defer srv.Close()

	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/memory/tok/changes", strings.NewReader("no-json"))
	req.Header.Set("Authorization", "Bearer tok")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("un cuerpo no-JSON debe dar 400, dio %d", resp.StatusCode)
	}
}

// newRawHub levanta el hub real con opciones y devuelve la URL base y el store (para inspección).
func newRawHub(t *testing.T, opts ...hub.Option) string {
	t.Helper()
	store, err := sqlite.OpenHubStore(context.Background(), filepath.Join(t.TempDir(), "hub.db"))
	if err != nil {
		t.Fatalf("OpenHubStore: %v", err)
	}
	srv := httptest.NewServer(hub.Handler(store, opts...))
	t.Cleanup(func() {
		srv.Close()
		store.Close()
	})
	return srv.URL
}

func doReq(t *testing.T, method, url, body string) int {
	t.Helper()
	req, _ := http.NewRequest(method, url, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer tok")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

func TestHealthzSinToken(t *testing.T) {
	base := newRawHub(t)
	resp, err := http.Get(base + "/healthz")
	if err != nil {
		t.Fatalf("healthz: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("healthz debe dar 200 sin token, dio %d", resp.StatusCode)
	}
	// El cliente real lo usa como Ping.
	if _, err := httpsync.NewClient(base).Ping(context.Background()); err != nil {
		t.Fatalf("Ping contra el hub real: %v", err)
	}
}

func TestFilasInvalidasDan400(t *testing.T) {
	base := newRawHub(t)
	url := base + "/memory/tok/changes"
	cases := map[string]string{
		"key vacía":      `{"changes":[{"key":"","op":"upsert","payload":{},"updated_at":"2026-07-07T10:00:00Z"}]}`,
		"op vacía":       `{"changes":[{"key":"k","op":"","payload":{},"updated_at":"2026-07-07T10:00:00Z"}]}`,
		"sin updated_at": `{"changes":[{"key":"k","op":"upsert","payload":{}}]}`,
		"sin payload":    `{"changes":[{"key":"k","op":"upsert","updated_at":"2026-07-07T10:00:00Z"}]}`,
		"payload null":   `{"changes":[{"key":"k","op":"upsert","payload":null,"updated_at":"2026-07-07T10:00:00Z"}]}`,
	}
	for name, body := range cases {
		if code := doReq(t, http.MethodPost, url, body); code != http.StatusBadRequest {
			t.Errorf("%s: se esperaba 400, fue %d", name, code)
		}
	}
	// Y nada de eso quedó guardado.
	changes, _, err := pull(context.Background(), httpsync.NewClient(base), "memory", "tok", 0)
	if err != nil || len(changes) != 0 {
		t.Fatalf("las filas inválidas no deben guardarse: %d cambios, err %v", len(changes), err)
	}
}

func TestCuerpoDemasiadoGrandeDa413(t *testing.T) {
	base := newRawHub(t, hub.WithMaxBodyBytes(64))
	body := `{"changes":[{"key":"k","op":"upsert","payload":{"x":"` + strings.Repeat("a", 200) + `"},"updated_at":"2026-07-07T10:00:00Z"}]}`
	if code := doReq(t, http.MethodPost, base+"/memory/tok/changes", body); code != http.StatusRequestEntityTooLarge {
		t.Fatalf("un cuerpo sobre el límite debe dar 413, dio %d", code)
	}
}

func TestParametrosDePullInvalidosDan400(t *testing.T) {
	base := newRawHub(t)
	for _, q := range []string{"since=abc", "since=-1", "limit=0", "limit=x"} {
		if code := doReq(t, http.MethodGet, base+"/memory/tok/changes?"+q, ""); code != http.StatusBadRequest {
			t.Errorf("%s: se esperaba 400, fue %d", q, code)
		}
	}
}

func TestPullPaginadoTraeTodoConElClienteReal(t *testing.T) {
	cl := httpsync.NewClient(newRawHub(t))
	ctx := context.Background()
	at := time.Date(2026, 7, 7, 10, 0, 0, 0, time.UTC)

	// 1203 filas: más de dos páginas del cliente (500) → el cliente debe recorrerlas todas.
	const n = 1203
	batch := make([]ports.Change, 0, n)
	for i := range n {
		batch = append(batch, change(fmt.Sprintf("k%04d", i), at, `{"i":1}`))
	}
	if err := push(ctx, cl, "memory", "tok", batch); err != nil {
		t.Fatalf("Push: %v", err)
	}
	changes, cursor, err := pull(ctx, cl, "memory", "tok", 0)
	if err != nil {
		t.Fatalf("Pull: %v", err)
	}
	if len(changes) != n || cursor != n {
		t.Fatalf("el pull paginado debe traer las %d filas con cursor %d: vino %d cursor %d", n, n, len(changes), cursor)
	}
}

func TestHubReiniciadoDevuelveCursorMenor(t *testing.T) {
	cl := httpsync.NewClient(newRawHub(t))
	ctx := context.Background()
	at := time.Date(2026, 7, 7, 10, 0, 0, 0, time.UTC)
	if err := push(ctx, cl, "memory", "tok", []ports.Change{change("a", at, `{}`)}); err != nil {
		t.Fatalf("Push: %v", err)
	}
	// El cliente cree ir por el 300 (de un hub anterior): recibe todo desde 0 y un cursor menor.
	changes, cursor, err := pull(ctx, cl, "memory", "tok", 300)
	if err != nil {
		t.Fatalf("Pull: %v", err)
	}
	if len(changes) != 1 || cursor != 1 {
		t.Fatalf("un hub reiniciado debe servir desde 0: %d cambios cursor %d", len(changes), cursor)
	}
}

// TestHubIDYReset cubre el contrato de red: sin hub_id (cliente antiguo) manda el cursor; con un hub_id
// ajeno se sirve desde 0 sea cual sea el cursor.
func TestHubIDYReset(t *testing.T) {
	store, err := sqlite.OpenHubStore(context.Background(), filepath.Join(t.TempDir(), "hub.db"))
	if err != nil {
		t.Fatalf("OpenHubStore: %v", err)
	}
	defer store.Close()
	srv := httptest.NewServer(hub.Handler(store))
	defer srv.Close()

	call := func(method, query, body string) (res struct {
		Changes []struct{ Key string } `json:"changes"`
		Reset   bool                   `json:"reset"`
		HubID   string                 `json:"hub_id"`
	}) {
		t.Helper()
		req, err := http.NewRequest(method, srv.URL+"/memory/tok/changes"+query, strings.NewReader(body))
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		req.Header.Set("Authorization", "Bearer tok")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, query, err)
		}
		defer resp.Body.Close()
		if err := json.NewDecoder(resp.Body).Decode(&res); err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("%s %s: %s, %v", method, query, resp.Status, err)
		}
		return res
	}

	row := func(key string) string {
		return `{"key":"` + key + `","op":"upsert","payload":{},"updated_at":"2026-07-07T10:00:00Z"}`
	}
	pushed := call(http.MethodPost, "", `{"changes":[`+row("a")+`,`+row("b")+`]}`)
	if store.ID() == "" || pushed.HubID != store.ID() {
		t.Fatalf("la subida debía responder el hub_id %q: %q", store.ID(), pushed.HubID)
	}

	for _, tc := range []struct {
		query string
		rows  int
		reset bool
	}{
		{"?since=1", 1, false},
		{"?since=1&hub_id=" + store.ID(), 1, false},
		{"?since=1&hub_id=otro", 2, true},
		{"?since=0&hub_id=otro", 2, true},
	} {
		got := call(http.MethodGet, tc.query, "")
		if len(got.Changes) != tc.rows || got.Reset != tc.reset || got.HubID != store.ID() {
			t.Errorf("%s: %d fila(s), reset=%v, hub_id=%q", tc.query, len(got.Changes), got.Reset, got.HubID)
		}
	}
}

// TestHealthzInformaElModo: con modo lo responde y el cliente lo lee; sin modo, la respuesta es la de
// un hub anterior.
func TestHealthzInformaElModo(t *testing.T) {
	cases := map[string]string{
		"":       `{"status":"ok"}`,
		"relay":  `{"mode":"relay","status":"ok"}`,
		"backup": `{"mode":"backup","status":"ok"}`,
	}
	for mode, want := range cases {
		srv := httptest.NewServer(hub.Handler(hub.NewMemoryStore(), hub.WithMode(mode)))
		defer srv.Close()

		resp, err := http.Get(srv.URL + "/healthz")
		if err != nil {
			t.Fatalf("healthz: %v", err)
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			t.Fatalf("leer healthz: %v", err)
		}
		if got := strings.TrimSpace(string(body)); got != want {
			t.Errorf("modo %q: cuerpo %s, se esperaba %s", mode, got, want)
		}
		if got, err := httpsync.NewClient(srv.URL).Ping(context.Background()); err != nil || got != mode {
			t.Errorf("Ping: %q, %v; se esperaba %q", got, err, mode)
		}
	}
}

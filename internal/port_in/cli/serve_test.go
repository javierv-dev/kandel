package cli

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/javierv-dev/kandel/internal/adapter/httpsync"
	"github.com/javierv-dev/kandel/internal/adapter/sqlite"
	"github.com/javierv-dev/kandel/internal/config"
	"github.com/javierv-dev/kandel/internal/domain"
	"github.com/javierv-dev/kandel/internal/hub"
	"github.com/javierv-dev/kandel/internal/ports"
	"github.com/javierv-dev/kandel/internal/service"
)

// hubTestApp aísla la prueba de la configuración de quien la corre y cablea OpenHub como cmd/kandel.
// opened cuenta las veces que se abrió el hub.db.
func hubTestApp(t *testing.T) (app *App, dir string, opened *int) {
	t.Helper()
	dir = t.TempDir()
	t.Setenv("KANDEL_DATA_DIR", dir)
	for _, k := range []config.Key{config.SyncHubMode, config.SyncHubAddr, config.SyncHubTLSCert,
		config.SyncHubTLSKey, config.SyncHubRate, config.SyncHubBackupDir, config.SyncHubBackupInterval,
		config.SyncHubBackupKeep} {
		t.Setenv(k.Env, "")
	}
	app, _, _, _, _ = newTestApp()
	opened = new(int)
	app.OpenHub = func(ctx context.Context) (hub.Store, func() error, error) {
		*opened++
		store, err := sqlite.OpenHubStore(ctx, filepath.Join(dir, "hub.db"))
		if err != nil {
			return nil, nil, err
		}
		return store, store.Close, nil
	}
	app.HubBackup = func(ctx context.Context, dest string) error {
		return sqlite.BackupHub(ctx, filepath.Join(dir, "hub.db"), dest)
	}
	app.HubRestore = func(ctx context.Context, src string) (string, error) {
		return sqlite.RestoreHub(ctx, src, filepath.Join(dir, "hub.db"))
	}
	return app, dir, opened
}

// startHub arranca `serve --sync-hub` en un puerto libre. Devuelve su URL, el modo que informa
// /healthz y una función que lo apaga.
func startHub(t *testing.T, app *App, args ...string) (url, mode string, stop func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("buscar puerto libre: %v", err)
	}
	addr := ln.Addr().String()
	ln.Close()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Dispatch(ctx, append([]string{"serve", "--sync-hub", "--addr", addr}, args...), app)
	}()
	stop = func() {
		t.Helper()
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("el hub terminó con error: %v", err)
			}
		case <-time.After(15 * time.Second):
			t.Fatal("el hub no se apagó")
		}
	}

	url = "http://" + addr
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); {
		select {
		case err := <-done:
			cancel()
			t.Fatalf("el hub no llegó a arrancar: %v", err)
		default:
		}
		resp, err := http.Get(url + "/healthz")
		if err != nil {
			time.Sleep(20 * time.Millisecond)
			continue
		}
		var health map[string]string
		err = json.NewDecoder(resp.Body).Decode(&health)
		resp.Body.Close()
		if err != nil {
			t.Fatalf("healthz: %v", err)
		}
		return url, health["mode"], stop
	}
	cancel()
	t.Fatal("el hub no respondió a tiempo")
	return "", "", nil
}

// dirFiles lista los nombres de la carpeta, para notar cualquier archivo nuevo (hub.db, -wal, -shm).
func dirFiles(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func TestHubRelayNoTocaHubDB(t *testing.T) {
	for _, existing := range []bool{false, true} {
		t.Run(map[bool]string{false: "sin hub.db", true: "con un hub.db previo"}[existing], func(t *testing.T) {
			ctx := context.Background()
			app, dir, opened := hubTestApp(t)
			path := filepath.Join(dir, "hub.db")
			var original []byte
			if existing {
				store, err := sqlite.OpenHubStore(ctx, path)
				if err != nil {
					t.Fatalf("OpenHubStore: %v", err)
				}
				if err := store.Apply(ctx, "memory", "tok", []hub.Change{{Key: "vieja", Op: "upsert",
					Payload: []byte("{}"), UpdatedAt: time.Unix(1700000000, 0)}}); err != nil {
					t.Fatalf("Apply: %v", err)
				}
				store.Close()
				if original, err = os.ReadFile(path); err != nil {
					t.Fatalf("leer hub.db: %v", err)
				}
			}
			before := dirFiles(t, dir)
			assertUntouched := func(when string) {
				t.Helper()
				if got := dirFiles(t, dir); !slices.Equal(got, before) {
					t.Errorf("%s: la carpeta cambió de %v a %v", when, before, got)
				}
				if !existing {
					return
				}
				if got, err := os.ReadFile(path); err != nil || !slices.Equal(got, original) {
					t.Errorf("%s: hub.db cambió (%v)", when, err)
				}
			}

			url, mode, stop := startHub(t, app, "--mode", "relay")
			if mode != "relay" {
				t.Errorf("healthz informa %q", mode)
			}
			client := httpsync.NewClient(url)
			if _, err := client.Push(ctx, "memory", "tok", []ports.Change{{Key: "nueva", Op: domain.SyncOpUpsert,
				Payload: []byte("{}"), UpdatedAt: time.Unix(1800000000, 0)}}); err != nil {
				t.Fatalf("Push: %v", err)
			}
			res, err := client.Pull(ctx, "memory", "tok", 0, "")
			if err != nil || len(res.Changes) != 1 || res.Changes[0].Key != "nueva" {
				t.Errorf("el hub relay solo debe servir lo recibido desde que arrancó: %+v, %v", res, err)
			}
			assertUntouched("en marcha")
			stop()
			assertUntouched("apagado")
			if *opened != 0 {
				t.Errorf("relay no debe abrir el hub.db (%d aperturas)", *opened)
			}
			out := app.Out.(interface{ String() string }).String()
			for _, want := range []string{"modo relay", "se pierden al apagar", "conserva las suyas"} {
				if !strings.Contains(out, want) {
					t.Errorf("el arranque debe decir %q:\n%s", want, out)
				}
			}
		})
	}
}

func TestHubModoFlagYConfiguracion(t *testing.T) {
	cases := []struct {
		name, env, file string
		args            []string
		want            string
	}{
		{name: "predeterminado", want: "backup"},
		{name: "archivo", file: "relay", want: "relay"},
		{name: "variable", env: "relay", want: "relay"},
		{name: "flag sobre variable", env: "relay", args: []string{"--mode", "backup"}, want: "backup"},
		{name: "flag sobre archivo", file: "backup", args: []string{"--mode=relay"}, want: "relay"},
		{name: "mayúsculas", args: []string{"--mode", "RELAY"}, want: "relay"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			app, dir, opened := hubTestApp(t)
			t.Setenv(config.SyncHubMode.Env, c.env)
			if c.file != "" {
				if err := config.Save(dir, map[string]string{config.SyncHubMode.File: c.file}); err != nil {
					t.Fatalf("Save: %v", err)
				}
			}
			_, mode, stop := startHub(t, app, c.args...)
			stop()
			if mode != c.want {
				t.Errorf("modo %q, se esperaba %q", mode, c.want)
			}
			backup := c.want == "backup"
			if got := slices.Contains(dirFiles(t, dir), "hub.db"); got != backup || (*opened == 1) != backup {
				t.Errorf("hub.db creado: %v (%d aperturas), se esperaba %v", got, *opened, backup)
			}
			if out := app.Out.(interface{ String() string }).String(); !strings.Contains(out, "modo "+c.want) {
				t.Errorf("el arranque debe decir el modo:\n%s", out)
			}
		})
	}
}

func TestHubModoRechazadoAntesDeAbrirNada(t *testing.T) {
	hubArgs := []string{"serve", "--sync-hub", "--addr", "127.0.0.1:0"}
	cases := []struct {
		name, env, file string
		args            []string
		want            string
	}{
		{name: "flag desconocido", args: append(hubArgs, "--mode", "puente"), want: `"puente": usa relay o backup`},
		{name: "flag vacío", env: "relay", args: append(hubArgs, "--mode="), want: "usa relay o backup"},
		{name: "variable desconocida", env: "puente", args: hubArgs, want: `"puente": usa relay o backup`},
		{name: "archivo desconocido", file: "puente", args: hubArgs, want: `"puente": usa relay o backup`},
		{name: "sin sync-hub", args: []string{"serve", "--addr", "127.0.0.1:0", "--mode", "relay"}, want: "--sync-hub"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			app, dir, opened := hubTestApp(t)
			t.Setenv(config.SyncHubMode.Env, c.env)
			if c.file != "" {
				if err := config.Save(dir, map[string]string{config.SyncHubMode.File: c.file}); err != nil {
					t.Fatalf("Save: %v", err)
				}
			}
			// Con plazo: si el modo se aceptara, el hub quedaría escuchando.
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			err := Dispatch(ctx, c.args, app)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("error %v, se esperaba uno con %q", err, c.want)
			}
			if *opened != 0 || slices.Contains(dirFiles(t, dir), "hub.db") {
				t.Errorf("no debía abrir el almacén (%d aperturas)", *opened)
			}
			if out := app.Out.(interface{ String() string }).String(); out != "" {
				t.Errorf("no debía arrancar:\n%s", out)
			}
		})
	}
}

func TestConfigSetValidaElModoDelHub(t *testing.T) {
	app, dir, _ := hubTestApp(t)
	if err := Dispatch(context.Background(), []string{"config", "set", "sync_hub_mode", "puente"}, app); err == nil {
		t.Error("un modo desconocido no debe guardarse")
	}
	if err := Dispatch(context.Background(), []string{"config", "set", "sync_hub_mode", "relay"}, app); err != nil {
		t.Fatalf("config set: %v", err)
	}
	if got := config.Get(dir, "sync_hub_mode"); got != "relay" {
		t.Errorf("quedó guardado %q", got)
	}
}

func TestSyncStatusModoYPublicado(t *testing.T) {
	const (
		notPublished = "publicado:  no (el próximo `kandel sync` publicará todas las memorias)"
		published    = "publicado:  sí, según la última sincronización"
		unknown      = "publicado:  no se puede saber (hub anterior"
	)
	down := context.DeadlineExceeded
	cases := map[string]struct {
		st   service.SyncStatus
		want []string
	}{
		"relay publicado": {service.SyncStatus{HubMode: "relay", Cursor: 3, HubID: "h1", PublishedHubID: "h1"},
			[]string{"modo:       relay", published}},
		"backup sin publicar": {service.SyncStatus{HubMode: "backup", Cursor: 3, HubID: "h1"},
			[]string{"modo:       backup", notPublished, "cursor:     3"}},
		"publicado en otro hub": {service.SyncStatus{HubMode: "relay", HubID: "h2", PublishedHubID: "h1"},
			[]string{notPublished, "todavía no se bajó nada"}},
		"nunca sincronizado": {service.SyncStatus{HubMode: "relay"}, []string{notPublished}},
		"hub anterior": {service.SyncStatus{Cursor: 3},
			[]string{"modo:       sin informar (hub anterior)", unknown}},
		"hub anterior con datos de otro": {service.SyncStatus{HubID: "h1", PublishedHubID: "h1"},
			[]string{"hub anterior", unknown}},
		"caído ya publicado": {service.SyncStatus{HubErr: down, Cursor: 3, HubID: "h1", PublishedHubID: "h1"},
			[]string{published}},
		"caído sin sincronizar":      {service.SyncStatus{HubErr: down}, []string{notPublished}},
		"caído y sin identificar":    {service.SyncStatus{HubErr: down, Cursor: 3}, []string{unknown}},
		"modo de una versión futura": {service.SyncStatus{HubMode: "x\x1b[2J"}, []string{`"x\x1b[2J" (desconocido`}},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			t.Setenv("KANDEL_DATA_DIR", t.TempDir())
			t.Setenv("KANDEL_SYNC_URL", "http://localhost:8766")
			t.Setenv("KANDEL_SYNC_TOKEN", strings.Repeat("x", 43))
			app, _, _, out, _ := newTestApp()
			app.Sync = &fakeSync{status: c.st}
			if err := Dispatch(context.Background(), []string{"sync", "status"}, app); err != nil {
				t.Fatalf("sync status: %v", err)
			}
			got := out.String()
			for _, want := range c.want {
				if !strings.Contains(got, want) {
					t.Errorf("falta %q:\n%s", want, got)
				}
			}
			// Sin respuesta del hub no hay modo que mostrar.
			if c.st.HubErr != nil && strings.Contains(got, "modo:") {
				t.Errorf("no debía mostrar el modo:\n%s", got)
			}
		})
	}
}

// TestSyncSweepSincronizaYSigueTrasUnError: el timer sube y baja, y un hub apagado no lo detiene.
func TestSyncSweepSincronizaYSigueTrasUnError(t *testing.T) {
	f := &sweepSync{calls: make(chan struct{}, 8)}
	f.autoErr = errors.New("hub apagado")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		runSyncSweep(ctx, &App{Sync: f}, time.Millisecond)
	}()
	for range 2 {
		select {
		case <-f.calls:
		case <-time.After(5 * time.Second):
			t.Fatal("el barrido debía seguir intentando tras el error")
		}
	}
	cancel()
	<-done

	f.autoErr = nil
	syncTick(context.Background(), &App{Sync: f})
	if !f.pushed || !f.pulled {
		t.Errorf("cada pasada debe subir y bajar: subió=%v bajó=%v", f.pushed, f.pulled)
	}
}

// sweepSync avisa de cada sincronización automática.
type sweepSync struct {
	fakeSync
	calls chan struct{}
}

func (s *sweepSync) AutoSync(ctx context.Context) (service.SyncReport, bool, error) {
	select {
	case s.calls <- struct{}{}:
	default:
	}
	return s.fakeSync.AutoSync(ctx)
}

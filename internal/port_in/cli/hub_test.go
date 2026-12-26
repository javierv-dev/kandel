package cli

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/javierv-dev/kandel/internal/adapter/httpsync"
	"github.com/javierv-dev/kandel/internal/adapter/sqlite"
	"github.com/javierv-dev/kandel/internal/config"
	"github.com/javierv-dev/kandel/internal/hub"
)

var backupNow = time.Date(2026, 7, 7, 10, 0, 0, 0, time.UTC)

// fakeBackups es un programador de copias con reloj manual. copy escribe un archivo en vez de copiar
// una base; fail hace que falle.
type fakeBackups struct {
	*hubBackups
	clock time.Time
	fail  error
	logs  []string
}

func newFakeBackups(t *testing.T, interval time.Duration, keep int) *fakeBackups {
	t.Helper()
	f := &fakeBackups{clock: backupNow}
	f.hubBackups = &hubBackups{
		dir: filepath.Join(t.TempDir(), "copias"), interval: interval, keep: keep,
		now:  func() time.Time { return f.clock },
		logf: func(format string, _ ...any) { f.logs = append(f.logs, format) },
		backup: func(_ context.Context, dest string) error {
			if f.fail != nil {
				return f.fail
			}
			if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
				return err
			}
			file, err := os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
			if err != nil {
				return err
			}
			return file.Close()
		},
	}
	return f
}

func (f *fakeBackups) put(t *testing.T, names ...string) {
	t.Helper()
	if err := os.MkdirAll(f.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range names {
		if err := os.WriteFile(filepath.Join(f.dir, name), []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func (f *fakeBackups) assertFiles(t *testing.T, want ...string) {
	t.Helper()
	slices.Sort(want)
	if got := dirFiles(t, f.dir); !slices.Equal(got, want) {
		t.Errorf("carpeta de copias: %v, se esperaba %v", got, want)
	}
}

func TestCopiasProgramadas(t *testing.T) {
	ctx := context.Background()
	const day = 24 * time.Hour

	t.Run("vence al arrancar sin copias", func(t *testing.T) {
		f := newFakeBackups(t, day, 14)
		if wait := f.tick(ctx); wait != day {
			t.Errorf("espera %v", wait)
		}
		f.assertFiles(t, "hub-20260707-100000.db")
	})

	t.Run("vence al arrancar con una antigua", func(t *testing.T) {
		f := newFakeBackups(t, day, 14)
		f.put(t, "hub-20260706-090000.db")
		f.tick(ctx)
		f.assertFiles(t, "hub-20260706-090000.db", "hub-20260707-100000.db")
	})

	t.Run("no vence hasta cumplir el intervalo desde la última", func(t *testing.T) {
		f := newFakeBackups(t, day, 14)
		f.put(t, "hub-20260707-090000.db")
		if wait := f.tick(ctx); wait != 23*time.Hour {
			t.Errorf("espera %v, se esperaban 23h", wait)
		}
		f.clock = f.clock.Add(23*time.Hour - time.Second)
		f.tick(ctx)
		f.assertFiles(t, "hub-20260707-090000.db")
		f.clock = f.clock.Add(time.Second)
		f.tick(ctx)
		f.assertFiles(t, "hub-20260707-090000.db", "hub-20260708-090000.db")
	})

	t.Run("una fecha futura no impide copiar", func(t *testing.T) {
		f := newFakeBackups(t, day, 1)
		f.put(t, "hub-20300101-000000.db", "hub-20260101-000000.db")
		f.tick(ctx)
		// Con keep 1 queda la recién hecha; la futura ni cuenta ni se borra.
		f.assertFiles(t, "hub-20260707-100000.db", "hub-20300101-000000.db")
		if wait := f.tick(ctx); wait != day {
			t.Errorf("tras copiar debe esperar el intervalo, no %v", wait)
		}
		f.clock = f.clock.Add(day)
		f.tick(ctx)
		f.assertFiles(t, "hub-20260708-100000.db", "hub-20300101-000000.db")
	})

	t.Run("un fallo se registra, no borra y se reintenta", func(t *testing.T) {
		f := newFakeBackups(t, day, 1)
		f.put(t, "hub-20260101-000000.db", "hub-20260102-000000.db")
		f.fail = errors.New("disco lleno")
		if wait := f.tick(ctx); wait != time.Hour {
			t.Errorf("espera tras el fallo: %v", wait)
		}
		f.assertFiles(t, "hub-20260101-000000.db", "hub-20260102-000000.db")
		if len(f.logs) != 1 {
			t.Errorf("registros: %v", f.logs)
		}
		f.fail = nil
		f.clock = f.clock.Add(30 * time.Minute)
		f.tick(ctx)
		f.assertFiles(t, "hub-20260101-000000.db", "hub-20260102-000000.db")
		f.clock = f.clock.Add(30 * time.Minute)
		f.tick(ctx)
		f.assertFiles(t, "hub-20260707-110000.db")
	})

	t.Run("reloj atrasado tras un fallo", func(t *testing.T) {
		f := newFakeBackups(t, day, 14)
		f.fail = errors.New("disco lleno")
		f.tick(ctx)
		f.fail = nil
		f.clock = f.clock.Add(-48 * time.Hour)
		f.tick(ctx)
		f.assertFiles(t, "hub-20260705-100000.db")
	})
}

func TestCopiasLimpiezaSoloTocaLasPropias(t *testing.T) {
	f := newFakeBackups(t, 24*time.Hour, 3)
	others := []string{
		"hub-20200101-000000.db.bak", "hub-20200101-000000.db-wal", "Hub-20200102-000000.db",
		"xhub-20200101-000000.db", "hub-20200101-000000.sqlite", "hub-2020011-000000.db",
		"hub-20201301-000000.db", "hub-20200230-000000.db", "hub-20200101-250000.db",
		"hub-20200101-000000 (1).db", "hub-anterior-20200101-000000.db", ".hub-copia-123.tmp", "hub.db",
	}
	f.put(t, others...)
	f.put(t, "hub-20260101-000000.db", "hub-20260102-000000.db", "hub-20260103-000000.db",
		"hub-20260104-000000.db")
	folder := "hub-20190101-000000.db"
	if err := os.Mkdir(filepath.Join(f.dir, folder), 0o700); err != nil {
		t.Fatal(err)
	}
	others = append(others, folder)
	// En Windows crear enlaces puede requerir privilegios: sin ellos se omite solo esa parte.
	outside := filepath.Join(t.TempDir(), "fuera.db")
	if err := os.WriteFile(outside, []byte("ajeno"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := "hub-20180101-000000.db"
	if err := os.Symlink(outside, filepath.Join(f.dir, link)); err != nil {
		t.Logf("sin enlaces simbólicos en esta máquina: %v", err)
	} else {
		others = append(others, link)
	}

	f.tick(context.Background())
	f.assertFiles(t, append(others, "hub-20260707-100000.db", "hub-20260104-000000.db",
		"hub-20260103-000000.db")...)
	if got, err := os.ReadFile(outside); err != nil || string(got) != "ajeno" {
		t.Errorf("se tocó el destino del enlace: %q, %v", got, err)
	}
}

func TestCopiasDelMismoSegundoNoSePisan(t *testing.T) {
	app, dir, _ := hubTestApp(t)
	ctx := context.Background()
	newHubDB(t, dir)
	backups := filepath.Join(dir, "copias")
	first, err := writeDatedHubCopy(ctx, backups, backupNow, app.HubBackup)
	if err != nil {
		t.Fatalf("primera: %v", err)
	}
	second, err := writeDatedHubCopy(ctx, backups, backupNow, app.HubBackup)
	if err != nil {
		t.Fatalf("segunda: %v", err)
	}
	want := []string{"hub-20260707-100000.db", "hub-20260707-100001.db"}
	if got := dirFiles(t, backups); !slices.Equal(got, want) || first == second {
		t.Errorf("copias: %v (%s, %s)", got, first, second)
	}
}

// newHubDB crea un hub.db con una fila, ya cerrado.
func newHubDB(t *testing.T, dir string) {
	t.Helper()
	store, err := sqlite.OpenHubStore(context.Background(), filepath.Join(dir, "hub.db"))
	if err != nil {
		t.Fatalf("OpenHubStore: %v", err)
	}
	defer store.Close()
	if err := store.Apply(context.Background(), "memory", "tok", []hub.Change{{Key: "a", Op: "upsert",
		Payload: []byte("{}"), UpdatedAt: backupNow}}); err != nil {
		t.Fatalf("Apply: %v", err)
	}
}

// signalBackup avisa en done de cada copia automática, haya salido bien o no.
func signalBackup(app *App) (done chan error) {
	done = make(chan error, 8)
	backup := app.HubBackup
	app.HubBackup = func(ctx context.Context, dest string) error {
		err := backup(ctx, dest)
		done <- err
		return err
	}
	return done
}

func waitBackup(t *testing.T, done chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(15 * time.Second):
		t.Fatal("no llegó la copia automática")
		return nil
	}
}

func TestHubCopiaAlArrancar(t *testing.T) {
	app, dir, _ := hubTestApp(t)
	done := signalBackup(app)
	_, _, stop := startHub(t, app)
	if err := waitBackup(t, done); err != nil {
		t.Errorf("copia: %v", err)
	}
	stop()
	got := dirFiles(t, filepath.Join(dir, "hub-backups"))
	if len(got) != 1 || !hubCopyPattern.MatchString(got[0]) {
		t.Errorf("copias: %v", got)
	}
	out := app.Out.(interface{ String() string }).String()
	if !strings.Contains(out, "cada 24h0m0s") || !strings.Contains(out, "se conservan 14") {
		t.Errorf("el arranque debe describir las copias:\n%s", out)
	}
}

func TestHubSigueSiLaCopiaFalla(t *testing.T) {
	app, dir, _ := hubTestApp(t)
	app.HubBackup = func(context.Context, string) error { return errors.New("disco lleno") }
	done := signalBackup(app)
	url, _, stop := startHub(t, app)
	defer stop()
	if err := waitBackup(t, done); err == nil {
		t.Error("la copia debía fallar")
	}
	res, err := httpsync.NewClient(url).Pull(context.Background(), "memory", "tok", 0, "")
	if err != nil {
		t.Errorf("el hub debía seguir respondiendo: %+v, %v", res, err)
	}
	if slices.Contains(dirFiles(t, dir), "hub-backups") {
		t.Error("la copia fallida no debía dejar nada")
	}
}

func TestHubSinCopias(t *testing.T) {
	for name, args := range map[string][]string{"intervalo 0": nil, "modo relay": {"--mode", "relay"}} {
		t.Run(name, func(t *testing.T) {
			app, dir, _ := hubTestApp(t)
			if args == nil {
				t.Setenv(config.SyncHubBackupInterval.Env, "0")
			}
			var calls int
			var mu sync.Mutex
			app.HubBackup = func(context.Context, string) error {
				mu.Lock()
				defer mu.Unlock()
				calls++
				return nil
			}
			_, _, stop := startHub(t, app, args...)
			time.Sleep(100 * time.Millisecond)
			stop()
			mu.Lock()
			defer mu.Unlock()
			if calls != 0 || slices.Contains(dirFiles(t, dir), "hub-backups") {
				t.Errorf("no debía copiar (%d copias): %v", calls, dirFiles(t, dir))
			}
		})
	}
}

// TestHubEsperaLaCopiaAntesDeCerrar: al apagar, la base sigue abierta hasta que la tarea termina.
func TestHubEsperaLaCopiaAntesDeCerrar(t *testing.T) {
	app, _, _ := hubTestApp(t)
	open := app.OpenHub
	var mu sync.Mutex
	var events []string
	record := func(e string) {
		mu.Lock()
		defer mu.Unlock()
		events = append(events, e)
	}
	app.OpenHub = func(ctx context.Context) (hub.Store, func() error, error) {
		store, closeStore, err := open(ctx)
		return store, func() error { record("base cerrada"); return closeStore() }, err
	}
	started := make(chan struct{})
	app.HubBackup = func(ctx context.Context, _ string) error {
		close(started)
		<-ctx.Done()
		time.Sleep(100 * time.Millisecond) // una copia que tarda en soltar la base
		record("copia terminada")
		return ctx.Err()
	}
	_, _, stop := startHub(t, app)
	<-started
	stop()
	if want := []string{"copia terminada", "base cerrada"}; !slices.Equal(events, want) {
		t.Errorf("orden %v, se esperaba %v", events, want)
	}
}

func TestHubAjustesDeCopiaInvalidos(t *testing.T) {
	cases := []struct {
		key   config.Key
		value string
	}{
		{config.SyncHubBackupInterval, "diario"},
		{config.SyncHubBackupInterval, "24"},
		{config.SyncHubBackupInterval, "-1h"},
		{config.SyncHubBackupKeep, "0"},
		{config.SyncHubBackupKeep, "-3"},
		{config.SyncHubBackupKeep, "muchas"},
		{config.SyncHubBackupKeep, "2.5"},
	}
	for _, c := range cases {
		for _, origin := range []string{"variable", "archivo"} {
			t.Run(origin+" "+c.key.File+"="+c.value, func(t *testing.T) {
				app, dir, opened := hubTestApp(t)
				if origin == "variable" {
					t.Setenv(c.key.Env, c.value)
				} else if err := config.Save(dir, map[string]string{c.key.File: c.value}); err != nil {
					t.Fatalf("Save: %v", err)
				}
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				err := Dispatch(ctx, []string{"serve", "--sync-hub", "--addr", "127.0.0.1:0"}, app)
				if err == nil || !strings.Contains(err.Error(), c.key.File) {
					t.Errorf("error %v, se esperaba uno sobre %s", err, c.key.File)
				}
				if *opened != 0 || app.Out.(interface{ String() string }).String() != "" {
					t.Error("no debía arrancar")
				}
				if err := Dispatch(context.Background(), []string{"config", "set", c.key.File, c.value}, app); err == nil {
					t.Error("config set no debe aceptar un valor inválido")
				}
			})
		}
	}
}

func TestHubBackupCLI(t *testing.T) {
	ctx := context.Background()
	app, dir, opened := hubTestApp(t)
	out := app.Out.(interface{ String() string })
	backups := filepath.Join(dir, "hub-backups")

	err := Dispatch(ctx, []string{"hub", "backup"}, app)
	if err == nil || !strings.Contains(err.Error(), "no hay hub.db") {
		t.Errorf("sin hub.db: %v", err)
	}
	if got := dirFiles(t, dir); len(got) != 0 {
		t.Errorf("no debía crear nada: %v", got)
	}

	newHubDB(t, dir)
	t.Setenv(config.SyncHubBackupKeep.Env, "1")
	for range 2 {
		if err := Dispatch(ctx, []string{"hub", "backup"}, app); err != nil {
			t.Fatalf("hub backup: %v", err)
		}
	}
	// El comando manual no limpia, aunque se supere el límite.
	if got := dirFiles(t, backups); len(got) != 2 {
		t.Errorf("copias: %v", got)
	}

	dest := filepath.Join(t.TempDir(), "nueva", "mi-copia.db")
	if err := Dispatch(ctx, []string{"hub", "backup", dest}, app); err != nil {
		t.Fatalf("hub backup destino: %v", err)
	}
	if !strings.Contains(out.String(), "copia del hub creada en "+dest) {
		t.Errorf("salida:\n%s", out.String())
	}
	if err := Dispatch(ctx, []string{"hub", "backup", dest}, app); !errors.Is(err, fs.ErrExist) {
		t.Errorf("destino existente: %v", err)
	}

	custom := filepath.Join(t.TempDir(), "otra")
	t.Setenv(config.SyncHubBackupDir.Env, custom)
	if err := Dispatch(ctx, []string{"hub", "backup"}, app); err != nil {
		t.Fatalf("hub backup en la carpeta configurada: %v", err)
	}
	if got := dirFiles(t, custom); len(got) != 1 || !hubCopyPattern.MatchString(got[0]) {
		t.Errorf("copias: %v", got)
	}
	if *opened != 0 {
		t.Errorf("copiar no debe abrir el almacén del hub (%d)", *opened)
	}
}

func TestHubRestoreCLI(t *testing.T) {
	ctx := context.Background()
	app, dir, _ := hubTestApp(t)
	t.Setenv(config.SyncHubBackupInterval.Env, "0")
	newHubDB(t, dir)
	out := app.Out.(interface{ String() string })
	dest := filepath.Join(t.TempDir(), "copia.db")

	_, _, stop := startHub(t, app)
	if err := Dispatch(ctx, []string{"hub", "backup", dest}, app); err != nil {
		t.Errorf("hub backup con el hub en marcha: %v", err)
	}
	err := Dispatch(ctx, []string{"hub", "restore", dest}, app)
	if err == nil || !strings.Contains(err.Error(), "el hub está activo") {
		t.Errorf("con el hub en marcha: %v", err)
	}
	stop()

	if err := Dispatch(ctx, []string{"hub", "restore", dest}, app); err != nil {
		t.Fatalf("hub restore: %v", err)
	}
	for _, want := range []string{"hub restaurado desde " + dest, "hub.db anterior quedó en " +
		filepath.Join(dir, "hub-anterior-"), "volverá a publicar lo que falte", "mem_restore"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("falta %q:\n%s", want, out.String())
		}
	}
	if err := Dispatch(ctx, []string{"hub", "restore", filepath.Join(dir, "no-existe.db")}, app); err == nil {
		t.Error("una copia inexistente debe fallar")
	}
}

func TestHubCLIErroresDeUso(t *testing.T) {
	cases := map[string]struct {
		args []string
		want string
	}{
		"sin subcomando":   {[]string{"hub"}, "falta el subcomando"},
		"desconocido":      {[]string{"hub", "borrar"}, "desconocido"},
		"dos destinos":     {[]string{"hub", "backup", "a", "b"}, "como mucho un destino"},
		"restore sin nada": {[]string{"hub", "restore"}, "exactamente una copia"},
		"restore con dos":  {[]string{"hub", "restore", "a", "b"}, "exactamente una copia"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			app, dir, _ := hubTestApp(t)
			err := Dispatch(context.Background(), c.args, app)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("error %v, se esperaba %q", err, c.want)
			}
			if errOut := app.Err.(interface{ String() string }).String(); !strings.Contains(errOut, "kandel hub restore") {
				t.Errorf("falta el uso:\n%s", errOut)
			}
			if got := dirFiles(t, dir); len(got) != 0 {
				t.Errorf("no debía crear nada: %v", got)
			}
		})
	}
}

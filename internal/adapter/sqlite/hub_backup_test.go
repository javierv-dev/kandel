package sqlite

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/javierv-dev/kandel/internal/hub"
)

var hubBackupStart = time.Date(2026, 7, 7, 10, 0, 0, 0, time.UTC)

// openTestHub abre (o crea) el hub.db de dir y lo cierra al terminar la prueba.
func openTestHub(t *testing.T, path string) *HubStore {
	t.Helper()
	s, err := OpenHubStore(context.Background(), path)
	if err != nil {
		t.Fatalf("OpenHubStore: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func applyKeys(t *testing.T, s *HubStore, keys ...string) {
	t.Helper()
	changes := make([]hub.Change, len(keys))
	for i, k := range keys {
		changes[i] = hubChange(k, hubBackupStart)
	}
	if err := s.Apply(context.Background(), "memory", "tok", changes); err != nil {
		t.Fatalf("Apply: %v", err)
	}
}

// hubFile crea un hub.db cerrado con esas claves y devuelve su ruta.
func hubFile(t *testing.T, keys ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "hub.db")
	s := openTestHub(t, path)
	applyKeys(t, s, keys...)
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	return path
}

// dumpRows devuelve todas las filas de hub_changes, con todas sus columnas, en orden estable.
func dumpRows(t *testing.T, path string) []string {
	t.Helper()
	db, err := openHubFile(path, 5000)
	if err != nil {
		t.Fatalf("abrir %s: %v", path, err)
	}
	defer db.Close()
	return queryStrings(t, db, `SELECT ns || '|' || token || '|' || key || '|' || server_seq || '|' || op || '|' ||
		hex(payload) || '|' || updated_at || '|' || project || '|' || received_at
		FROM hub_changes ORDER BY ns, token, server_seq`)
}

func queryStrings(t *testing.T, db *sql.DB, query string) []string {
	t.Helper()
	rows, err := db.Query(query)
	if err != nil {
		t.Fatalf("consultar: %v", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			t.Fatalf("escanear: %v", err)
		}
		out = append(out, v)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("recorrer: %v", err)
	}
	return out
}

func readHubID(t *testing.T, path string) string {
	t.Helper()
	db, err := openHubFile(path, 5000)
	if err != nil {
		t.Fatalf("abrir %s: %v", path, err)
	}
	defer db.Close()
	ids := queryStrings(t, db, `SELECT value FROM hub_meta WHERE key = 'hub_id'`)
	if len(ids) != 1 {
		t.Fatalf("hub_id en %s: %v", path, ids)
	}
	return ids[0]
}

func fileHash(t *testing.T, path string) [sha256.Size]byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("leer %s: %v", path, err)
	}
	return sha256.Sum256(raw)
}

func fileNames(t *testing.T, dir string) []string {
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

func TestBackupHubContieneLasMismasFilas(t *testing.T) {
	source := filepath.Join(t.TempDir(), "hub.db")
	s := openTestHub(t, source)
	applyKeys(t, s, "a", "b")
	applyKeys(t, s, "c")

	// Carpeta que no existe y caracteres con significado en una URI o en SQL.
	dest := filepath.Join(t.TempDir(), "no existe 100% #1", "copia d'hoy.db")
	if err := BackupHub(context.Background(), source, dest); err != nil {
		t.Fatalf("BackupHub con el hub abierto: %v", err)
	}
	want := dumpRows(t, source)
	if got := dumpRows(t, dest); len(got) != 3 || !slices.Equal(got, want) {
		t.Errorf("filas de la copia:\n%v\nse esperaban:\n%v", got, want)
	}
	if got := readHubID(t, dest); got != s.ID() {
		t.Errorf("la copia debe conservar el hub_id: %q", got)
	}
	if got := fileNames(t, filepath.Dir(dest)); !slices.Equal(got, []string{filepath.Base(dest)}) {
		t.Errorf("quedaron restos junto a la copia: %v", got)
	}
}

// TestBackupHubConEscritoresSimultaneos: cada copia es el estado de un instante. Los lotes entran
// enteros y server_seq es correlativo, así que un lote a medias o un hueco delatarían una mezcla.
func TestBackupHubConEscritoresSimultaneos(t *testing.T) {
	const writers, batch = 3, 25
	source := filepath.Join(t.TempDir(), "hub.db")
	s := openTestHub(t, source)
	applyKeys(t, s, seqKeys("inicial", batch)...)

	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	for w := range writers {
		wg.Go(func() {
			for n := 0; ctx.Err() == nil && n < 200; n++ {
				var changes []hub.Change
				for _, k := range seqKeys(fmt.Sprintf("w%d-%d", w, n), batch) {
					changes = append(changes, hubChange(k, hubBackupStart))
				}
				if err := s.Apply(context.Background(), "memory", "tok", changes); err != nil {
					t.Errorf("Apply: %v", err)
					return
				}
				time.Sleep(time.Millisecond)
			}
		})
	}

	dir := t.TempDir()
	var sizes []int
	for i := range 5 {
		dest := filepath.Join(dir, fmt.Sprintf("copia-%d.db", i))
		if err := BackupHub(context.Background(), source, dest); err != nil {
			t.Errorf("BackupHub con escritores: %v", err)
			break
		}
		db, err := openHubFile(dest, 5000)
		if err != nil {
			t.Fatalf("abrir la copia: %v", err)
		}
		got := queryStrings(t, db, `SELECT COUNT(*) || ' ' || MAX(server_seq) FROM hub_changes`)[0]
		partial := queryStrings(t, db, `SELECT substr(key, 1, instr(key, '/')) AS lote FROM hub_changes
			GROUP BY lote HAVING COUNT(*) <> 25`)
		db.Close()
		var count, top int
		fmt.Sscan(got, &count, &top)
		if count != top || count%batch != 0 || len(partial) > 0 {
			t.Errorf("copia incoherente: %d filas, seq máximo %d, lotes a medias %v", count, top, partial)
		}
		sizes = append(sizes, count)
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	wg.Wait()
	if len(sizes) == 5 && sizes[0] == sizes[4] {
		t.Errorf("las escrituras debían avanzar entre copias: %v", sizes)
	}
}

func seqKeys(prefix string, n int) []string {
	keys := make([]string, n)
	for i := range keys {
		keys[i] = fmt.Sprintf("%s/%d", prefix, i)
	}
	return keys
}

func TestBackupHubNoSobrescribe(t *testing.T) {
	source := hubFile(t, "a")
	dir := t.TempDir()
	dest := filepath.Join(dir, "copia.db")
	if err := os.WriteFile(dest, []byte("ajeno"), 0o644); err != nil {
		t.Fatal(err)
	}
	err := BackupHub(context.Background(), source, dest)
	if !errors.Is(err, fs.ErrExist) || !strings.Contains(err.Error(), "ya existe") {
		t.Errorf("error %v, se esperaba que el destino ya existe", err)
	}
	if got, _ := os.ReadFile(dest); string(got) != "ajeno" {
		t.Errorf("se pisó el destino: %q", got)
	}
	if got := fileNames(t, dir); !slices.Equal(got, []string{"copia.db"}) {
		t.Errorf("quedaron restos: %v", got)
	}
	// El propio hub.db tampoco se pisa.
	before := fileHash(t, source)
	if err := BackupHub(context.Background(), source, source); !errors.Is(err, fs.ErrExist) {
		t.Errorf("copiar sobre hub.db: %v", err)
	}
	if fileHash(t, source) != before {
		t.Error("hub.db cambió")
	}
}

func TestBackupHubSinHubDB(t *testing.T) {
	dir := t.TempDir()
	source, dest := filepath.Join(dir, "hub.db"), filepath.Join(dir, "copias", "c.db")
	err := BackupHub(context.Background(), source, dest)
	if err == nil || !strings.Contains(err.Error(), "no hay hub.db") {
		t.Errorf("error %v", err)
	}
	if got := fileNames(t, dir); len(got) != 0 {
		t.Errorf("no debía crear nada: %v", got)
	}
}

// corruptPages pisa con basura la segunda mitad del archivo: la cabecera sigue siendo válida, así que
// el fallo aparece a mitad del trabajo.
func corruptPages(t *testing.T, path string) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for i := len(raw) / 2; i < len(raw); i++ {
		raw[i] = 0xAB
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestBackupHubFalloAMitadSinRestos(t *testing.T) {
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	cases := map[string]struct {
		ctx    context.Context
		damage func(t *testing.T, path string)
	}{
		"origen dañado": {context.Background(), corruptPages},
		"cancelada":     {cancelled, func(*testing.T, string) {}},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			source := hubFile(t, seqKeys("k", 500)...)
			c.damage(t, source)
			dir := t.TempDir()
			if err := BackupHub(c.ctx, source, filepath.Join(dir, "hub-20260707-100000.db")); err == nil {
				t.Fatal("la copia debía fallar")
			}
			if got := fileNames(t, dir); len(got) != 0 {
				t.Errorf("quedaron restos: %v", got)
			}
		})
	}
}

func TestRestoreHub(t *testing.T) {
	ctx := context.Background()
	target := filepath.Join(t.TempDir(), "hub.db")
	s := openTestHub(t, target)
	applyKeys(t, s, "a", "b")
	copyPath := filepath.Join(t.TempDir(), "copia.db")
	if err := BackupHub(ctx, target, copyPath); err != nil {
		t.Fatalf("BackupHub: %v", err)
	}
	applyKeys(t, s, "c")
	oldID := s.ID()
	s.Close()
	current, inCopy, copyHash := dumpRows(t, target), dumpRows(t, copyPath), fileHash(t, copyPath)

	previous, err := RestoreHub(ctx, copyPath, target)
	if err != nil {
		t.Fatalf("RestoreHub: %v", err)
	}
	if got := dumpRows(t, target); !slices.Equal(got, inCopy) {
		t.Errorf("hub.db restaurado: %v, se esperaba %v", got, inCopy)
	}
	if got := dumpRows(t, previous); !slices.Equal(got, current) || readHubID(t, previous) != oldID {
		t.Errorf("hub.db anterior: %v, se esperaba %v", got, current)
	}
	if id := readHubID(t, target); id == oldID || id == "" {
		t.Errorf("la restauración necesita un hub_id nuevo: %q", id)
	}
	if fileHash(t, copyPath) != copyHash {
		t.Error("la copia cambió")
	}
	if got := fileNames(t, filepath.Dir(copyPath)); !slices.Equal(got, []string{"copia.db"}) {
		t.Errorf("no debía dejar nada junto a la copia: %v", got)
	}
	want := []string{filepath.Base(previous), "hub.db"}
	if got := fileNames(t, filepath.Dir(target)); !slices.Equal(got, want) {
		t.Errorf("carpeta de datos: %v, se esperaba %v", got, want)
	}

	// Restaurar otra vez en el mismo segundo no pisa el anterior.
	again, err := RestoreHub(ctx, copyPath, target)
	if err != nil || again == previous {
		t.Fatalf("segunda restauración: %q, %v", again, err)
	}
	if got := dumpRows(t, previous); !slices.Equal(got, current) {
		t.Errorf("se pisó el primer hub.db anterior: %v", got)
	}
	// Y el hub restaurado funciona.
	restored := openTestHub(t, target)
	applyKeys(t, restored, "d")
	if page, err := restored.Since(ctx, "memory", "tok", 0, 0); err != nil || len(page.Changes) != 3 {
		t.Errorf("hub restaurado: %+v, %v", page, err)
	}
}

func TestRestoreHubConElHubActivo(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	target := filepath.Join(dir, "hub.db")
	s := openTestHub(t, target) // abierto e inactivo, como un hub sin peticiones
	applyKeys(t, s, "a")
	copyPath := filepath.Join(t.TempDir(), "copia.db")
	if err := BackupHub(ctx, target, copyPath); err != nil {
		t.Fatalf("BackupHub: %v", err)
	}
	applyKeys(t, s, "b")
	before, names := fileHash(t, target), fileNames(t, dir)

	if _, err := RestoreHub(ctx, copyPath, target); !errors.Is(err, errHubInUse) {
		t.Fatalf("error %v, se esperaba hub activo", err)
	}
	if fileHash(t, target) != before || !slices.Equal(fileNames(t, dir), names) {
		t.Errorf("la carpeta cambió: %v", fileNames(t, dir))
	}
	applyKeys(t, s, "c")
	if page, err := s.Since(ctx, "memory", "tok", 0, 0); err != nil || len(page.Changes) != 3 {
		t.Errorf("el hub debía seguir funcionando: %+v, %v", page, err)
	}

	// Aunque el pool descarte sus conexiones, el hub sigue contando como activo.
	s.db.SetMaxIdleConns(0)
	if _, err := RestoreHub(ctx, copyPath, target); !errors.Is(err, errHubInUse) {
		t.Errorf("con el pool vacío: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := RestoreHub(ctx, copyPath, target); err != nil {
		t.Errorf("con el hub cerrado: %v", err)
	}
}

func TestRestoreHubRechazaLoQueNoEsUnHub(t *testing.T) {
	ctx := context.Background()
	cases := map[string]func(t *testing.T, path string){
		"inexistente": func(*testing.T, string) {},
		"vacío":       writeBytes(nil),
		"basura":      writeBytes([]byte(strings.Repeat("esto no es una base ", 500))),
		"truncada": func(t *testing.T, path string) {
			raw, err := os.ReadFile(hubFile(t, seqKeys("k", 500)...))
			if err != nil {
				t.Fatal(err)
			}
			writeBytes(raw[:len(raw)/2])(t, path)
		},
		"páginas dañadas": func(t *testing.T, path string) {
			if err := os.Rename(hubFile(t, seqKeys("k", 500)...), path); err != nil {
				t.Fatal(err)
			}
			corruptPages(t, path)
		},
		"kandel.db": func(t *testing.T, path string) {
			db, err := Open(ctx, path)
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			db.Close()
		},
		"carpeta": func(t *testing.T, path string) {
			if err := os.Mkdir(path, 0o755); err != nil {
				t.Fatal(err)
			}
		},
		"con -wal pendiente": func(t *testing.T, path string) {
			if err := os.Rename(hubFile(t, "a"), path); err != nil {
				t.Fatal(err)
			}
			writeBytes([]byte("pendiente"))(t, path+"-wal")
		},
	}
	for name, create := range cases {
		t.Run(name, func(t *testing.T) {
			target := hubFile(t, "a", "b")
			before := fileHash(t, target)
			copyPath := filepath.Join(t.TempDir(), "copia.db")
			create(t, copyPath)
			copies := fileNames(t, filepath.Dir(copyPath))

			if _, err := RestoreHub(ctx, copyPath, target); err == nil {
				t.Fatal("debía rechazarse")
			}
			if fileHash(t, target) != before {
				t.Error("hub.db cambió")
			}
			if got := fileNames(t, filepath.Dir(target)); !slices.Equal(got, []string{"hub.db"}) {
				t.Errorf("quedaron restos: %v", got)
			}
			if got := fileNames(t, filepath.Dir(copyPath)); !slices.Equal(got, copies) {
				t.Errorf("cambió la carpeta de la copia: %v", got)
			}
		})
	}

	t.Run("el propio hub.db", func(t *testing.T) {
		target := hubFile(t, "a")
		before := fileHash(t, target)
		_, err := RestoreHub(ctx, target, target)
		if err == nil || !strings.Contains(err.Error(), "propio hub.db") {
			t.Errorf("error %v", err)
		}
		if fileHash(t, target) != before {
			t.Error("hub.db cambió")
		}
	})
}

func writeBytes(raw []byte) func(t *testing.T, path string) {
	return func(t *testing.T, path string) {
		t.Helper()
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// TestRestoreHubConservaLoQueEstabaEnElWAL: un hub que se cortó sin cerrar deja filas solo en el
// -wal; el hub.db anterior debe quedar completo por sí solo.
func TestRestoreHubConservaLoQueEstabaEnElWAL(t *testing.T) {
	ctx := context.Background()
	live := filepath.Join(t.TempDir(), "hub.db")
	s := openTestHub(t, live)
	applyKeys(t, s, "a", "b", "c")
	target := filepath.Join(t.TempDir(), "hub.db")
	for _, suffix := range []string{"", "-wal"} {
		if err := copyFile(live+suffix, target+suffix); err != nil {
			t.Fatalf("copiar %q: %v", suffix, err)
		}
	}
	// Sin el -wal no están las filas: la prueba de que solo vivían ahí.
	alone := filepath.Join(t.TempDir(), "solo.db")
	if err := copyFile(target, alone); err != nil {
		t.Fatal(err)
	}
	if db, err := openHubFile(alone, 100); err == nil {
		var n int
		if err := db.QueryRow(`SELECT COUNT(*) FROM hub_changes`).Scan(&n); err == nil && n == 3 {
			t.Fatal("las filas ya estaban en hub.db; la prueba no cubre el WAL")
		}
		db.Close()
	}

	previous, err := RestoreHub(ctx, hubFile(t, "vieja"), target)
	if err != nil {
		t.Fatalf("RestoreHub: %v", err)
	}
	if got := fileNames(t, filepath.Dir(target)); !slices.Equal(got, []string{filepath.Base(previous), "hub.db"}) {
		t.Errorf("no debían quedar -wal ni -shm: %v", got)
	}
	if got := dumpRows(t, previous); len(got) != 3 {
		t.Errorf("el anterior perdió filas: %v", got)
	}
	if got := dumpRows(t, target); len(got) != 1 {
		t.Errorf("hub.db restaurado: %v", got)
	}
}

func copyFile(src, dest string) error {
	raw, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	return os.WriteFile(dest, raw, 0o600)
}

func TestRestoreHubSinHubPrevio(t *testing.T) {
	copyPath := hubFile(t, "a")
	// Una PC nueva: ni la carpeta de datos existe.
	target := filepath.Join(t.TempDir(), "datos", "hub.db")
	previous, err := RestoreHub(context.Background(), copyPath, target)
	if err != nil || previous != "" {
		t.Fatalf("RestoreHub: %q, %v", previous, err)
	}
	if got := dumpRows(t, target); !slices.Equal(got, dumpRows(t, copyPath)) {
		t.Errorf("filas: %v", got)
	}
	if readHubID(t, target) == readHubID(t, copyPath) {
		t.Error("la restauración necesita un hub_id nuevo")
	}
	if got := fileNames(t, filepath.Dir(target)); !slices.Equal(got, []string{"hub.db"}) {
		t.Errorf("carpeta: %v", got)
	}
}

// TestRestoreHubApartaElWALHuerfano: junto a la base restaurada la corrompería.
func TestRestoreHubApartaElWALHuerfano(t *testing.T) {
	target := filepath.Join(t.TempDir(), "hub.db")
	writeBytes([]byte("wal huérfano"))(t, target+"-wal")
	if _, err := RestoreHub(context.Background(), hubFile(t, "a"), target); err != nil {
		t.Fatalf("RestoreHub: %v", err)
	}
	if _, err := os.Stat(target + "-wal"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("el -wal huérfano sigue ahí: %v", err)
	}
	if got := dumpRows(t, target); len(got) != 1 {
		t.Errorf("filas: %v", got)
	}
}

func TestRestoreHubSobreUnHubDañado(t *testing.T) {
	target := filepath.Join(t.TempDir(), "hub.db")
	damaged := []byte(strings.Repeat("hub.db ilegible ", 500))
	writeBytes(damaged)(t, target)
	previous, err := RestoreHub(context.Background(), hubFile(t, "a"), target)
	if err != nil {
		t.Fatalf("RestoreHub: %v", err)
	}
	if got, _ := os.ReadFile(previous); !slices.Equal(got, damaged) {
		t.Error("el hub.db dañado debe conservarse tal cual")
	}
	if got := dumpRows(t, target); len(got) != 1 {
		t.Errorf("filas: %v", got)
	}
}

// TestRestoreHubCopiaSinHubMeta: las copias de hub.db anteriores a hub_id también sirven.
func TestRestoreHubCopiaSinHubMeta(t *testing.T) {
	copyPath := hubFile(t, "a", "b")
	db, err := sql.Open("sqlite", buildDSN(copyPath))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`DROP TABLE hub_meta`); err != nil {
		t.Fatalf("quitar hub_meta: %v", err)
	}
	db.Close()
	before := fileHash(t, copyPath)

	target := hubFile(t, "otra")
	if _, err := RestoreHub(context.Background(), copyPath, target); err != nil {
		t.Fatalf("RestoreHub: %v", err)
	}
	if got := dumpRows(t, target); len(got) != 2 {
		t.Errorf("filas: %v", got)
	}
	if readHubID(t, target) == "" {
		t.Error("falta el hub_id")
	}
	if fileHash(t, copyPath) != before {
		t.Error("la copia cambió")
	}
}

func TestRestoreHubFalloAlInstalarDejaElOriginal(t *testing.T) {
	live := filepath.Join(t.TempDir(), "hub.db")
	s := openTestHub(t, live)
	applyKeys(t, s, "a", "b")
	// Con -wal pendiente, para comprobar que también vuelve a su sitio o queda dentro de hub.db.
	target := filepath.Join(t.TempDir(), "hub.db")
	for _, suffix := range []string{"", "-wal"} {
		if err := copyFile(live+suffix, target+suffix); err != nil {
			t.Fatal(err)
		}
	}
	renameHubFile = func(string, string) error { return errors.New("disco lleno") }
	t.Cleanup(func() { renameHubFile = os.Rename })

	_, err := RestoreHub(context.Background(), hubFile(t, "vieja"), target)
	if err == nil || !strings.Contains(err.Error(), "disco lleno") {
		t.Fatalf("error %v", err)
	}
	if got := fileNames(t, filepath.Dir(target)); !slices.Equal(got, []string{"hub.db"}) {
		t.Errorf("carpeta: %v", got)
	}
	if got := dumpRows(t, target); len(got) != 2 {
		t.Errorf("el hub.db original perdió filas: %v", got)
	}
}

// TestCopiasDelHubSoloParaElUsuario: contienen memorias y tokens en claro.
func TestCopiasDelHubSoloParaElUsuario(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows no usa permisos de archivo de Unix")
	}
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "copias")
	copyPath := filepath.Join(dir, "copia.db")
	if err := BackupHub(ctx, hubFile(t, "a"), copyPath); err != nil {
		t.Fatalf("BackupHub: %v", err)
	}
	target := hubFile(t, "b")
	previous, err := RestoreHub(ctx, copyPath, target)
	if err != nil {
		t.Fatalf("RestoreHub: %v", err)
	}
	for path, want := range map[string]fs.FileMode{dir: 0o700, copyPath: 0o600, target: 0o600, previous: 0o600} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != want {
			t.Errorf("%s: permisos %o, se esperaba %o", path, got, want)
		}
	}
}

package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

const (
	envCrashChild = "KANDEL_CRASH_CHILD"
	envCrashSync  = "KANDEL_CRASH_SYNC"
	envCrashPath  = "KANDEL_DB_CRASH_PATH"

	// crashTotal es cuántas transacciones intenta el hijo; crashAt es la que deja a medias.
	crashTotal = 50
	crashAt    = 25
	// crashExitCode es el código con el que el hijo sale a propósito. Los demás códigos del hijo
	// señalan un fallo ANTES del crash simulado, y el padre debe tratarlos como error del test.
	crashExitCode = 9
)

// TestDurabilityCrash comprueba que la caída del PROCESO a mitad de una transacción no corrompe la
// base y que se conservan todas las transacciones confirmadas antes de la caída.
//
// Alcance: os.Exit simula un kill -9 del proceso, no un apagón. Lo ya escrito sigue en la caché de
// páginas del sistema operativo y sobrevive, así que este test no puede distinguir
// synchronous=NORMAL de FULL (esa diferencia solo aparece si se pierde la caché, es decir, con un
// corte de energía o una caída del sistema). Corre en ambos modos para cubrir los dos pragmas que
// usa kandel, no para compararlos.
func TestDurabilityCrash(t *testing.T) {
	if os.Getenv(envCrashChild) == "1" {
		os.Exit(runCrashChild())
	}

	for _, syncMode := range []string{"NORMAL", "FULL"} {
		t.Run(syncMode, func(t *testing.T) {
			dbPath := filepath.Join(t.TempDir(), "crash.db")

			// Crear la base con el esquema real (migraciones incluidas).
			db, err := Open(context.Background(), dbPath)
			if err != nil {
				t.Fatal(err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}

			// Proceso hijo: escribe y sale de golpe a mitad de la transacción crashAt.
			cmd := exec.Command(os.Args[0], "-test.run=^TestDurabilityCrash$")
			cmd.Env = append(os.Environ(),
				envCrashChild+"=1",
				envCrashSync+"="+syncMode,
				envCrashPath+"="+dbPath,
			)
			out, err := cmd.CombinedOutput()
			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) || exitErr.ExitCode() != crashExitCode {
				t.Fatalf("el hijo debía salir con código %d en el crash simulado; obtuvo %v\n%s", crashExitCode, err, out)
			}

			db2, err := sql.Open("sqlite", dbPath)
			if err != nil {
				t.Fatalf("reabrir la base tras el crash: %v", err)
			}
			defer db2.Close()

			var res string
			if err := db2.QueryRow("PRAGMA integrity_check").Scan(&res); err != nil {
				t.Fatalf("leer integrity_check: %v", err)
			}
			if res != "ok" {
				t.Fatalf("corrupción detectada: integrity_check devolvió %q", res)
			}

			// Las crashAt-1 transacciones confirmadas deben estar; la que quedó a medias, no.
			var count int
			if err := db2.QueryRow("SELECT COUNT(*) FROM memories WHERE session_id = 'sess_crash'").Scan(&count); err != nil {
				t.Fatalf("contar memorias: %v", err)
			}
			if count != crashAt-1 {
				t.Fatalf("modo %s: se esperaban %d transacciones confirmadas, hay %d", syncMode, crashAt-1, count)
			}
		})
	}
}

// runCrashChild es el cuerpo del proceso hijo. Devuelve el código de salida: crashExitCode cuando
// llega al crash simulado; cualquier otro valor indica que falló antes (y el padre lo reporta).
func runCrashChild() int {
	dbPath := os.Getenv(envCrashPath)
	syncMode := os.Getenv(envCrashSync)

	// Apertura cruda con el pragma de sincronía que se quiere ejercitar.
	db, err := sql.Open("sqlite", dbPath+"?_pragma=journal_mode(wal)&_pragma=synchronous("+syncMode+")")
	if err != nil {
		fmt.Fprintln(os.Stderr, "abrir:", err)
		return 1
	}

	now := time.Now().UTC().Format(timeLayout)
	for i := 1; i <= crashTotal; i++ {
		tx, err := db.Begin()
		if err != nil {
			fmt.Fprintln(os.Stderr, "begin:", err)
			return 2
		}
		_, err = tx.Exec(`INSERT INTO memories (session_id, project, type, scope, title, content, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			"sess_crash", "proj", "discovery", "project", fmt.Sprintf("Title %d", i), "Content", now, now)
		if err != nil {
			fmt.Fprintln(os.Stderr, "insert:", err)
			return 3
		}
		if i == crashAt {
			// Salida brusca con la transacción abierta, sin commit ni Close: los defer no corren.
			os.Exit(crashExitCode)
		}
		if err := tx.Commit(); err != nil {
			fmt.Fprintln(os.Stderr, "commit:", err)
			return 4
		}
	}
	return 0
}

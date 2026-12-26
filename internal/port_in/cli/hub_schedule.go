package cli

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"time"

	"github.com/javierv-dev/kandel/internal/config"
)

// Copias con fecha del hub: cómo se llaman, cuándo toca hacerlas y cuáles se borran. La copia en sí
// la hace App.HubBackup.

const (
	hubCopyLayout = "20060102-150405"
	// hubBackupPoll es cada cuánto se vuelve a mirar el reloj. Un único temporizador de 24h se atrasa
	// si la máquina se suspende o cambia la hora.
	hubBackupPoll = time.Minute
	// hubBackupRetry acota la espera tras un fallo, para no dejar un día entero sin copia.
	hubBackupRetry = time.Hour
	// hubClockSlack es cuánto puede adelantarse la fecha de una copia sin considerarla del futuro:
	// cubre los segundos que se corre un nombre repetido y los ajustes pequeños de hora.
	hubClockSlack = time.Minute
)

var hubCopyPattern = regexp.MustCompile(`^hub-(\d{8}-\d{6})\.db$`)

func hubCopyName(at time.Time) string { return "hub-" + at.UTC().Format(hubCopyLayout) + ".db" }

type hubCopy struct {
	path string
	at   time.Time
}

// listHubCopies devuelve las copias con fecha de dir, de la más reciente a la más antigua. Solo
// archivos normales con el nombre exacto y una fecha que exista: todo lo demás es ajeno.
func listHubCopies(dir string) ([]hubCopy, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var copies []hubCopy
	for _, e := range entries {
		m := hubCopyPattern.FindStringSubmatch(e.Name())
		if m == nil || !e.Type().IsRegular() {
			continue
		}
		if at, err := time.Parse(hubCopyLayout, m[1]); err == nil {
			copies = append(copies, hubCopy{path: filepath.Join(dir, e.Name()), at: at})
		}
	}
	slices.SortFunc(copies, func(a, b hubCopy) int { return b.at.Compare(a.at) })
	return copies, nil
}

// writeDatedHubCopy crea en dir una copia con la fecha at. Si el nombre ya está tomado (otra copia en
// el mismo segundo) prueba con los segundos siguientes.
func writeDatedHubCopy(ctx context.Context, dir string, at time.Time,
	backup func(context.Context, string) error) (string, error) {
	var err error
	for i := range 30 {
		dest := filepath.Join(dir, hubCopyName(at.Add(time.Duration(i)*time.Second)))
		if err = backup(ctx, dest); err == nil {
			return dest, nil
		}
		if !errors.Is(err, fs.ErrExist) {
			break
		}
	}
	return "", err
}

// pruneHubCopies borra las copias más antiguas que excedan keep. just, la recién hecha, cuenta y nunca
// se borra. Las fechadas en el futuro (reloj cambiado) ni cuentan ni se borran: no se sabe cuál es su
// antigüedad.
func pruneHubCopies(dir, just string, now time.Time, keep int, logf func(string, ...any)) {
	copies, err := listHubCopies(dir)
	if err != nil {
		logf("copias del hub: no se pudo revisar %s: %v", dir, err)
		return
	}
	kept := 1
	for _, c := range copies {
		if c.path == just || c.at.After(now.Add(hubClockSlack)) {
			continue
		}
		if kept < keep {
			kept++
			continue
		}
		if err := os.Remove(c.path); err != nil {
			logf("copias del hub: no se pudo borrar %s: %v", c.path, err)
		}
	}
}

// hubBackups programa las copias automáticas del hub.
type hubBackups struct {
	dir      string
	interval time.Duration // 0: desactivadas
	keep     int
	backup   func(context.Context, string) error
	now      func() time.Time
	logf     func(string, ...any)
	retryAt  time.Time
}

// configuredHubBackups lee y valida los ajustes de las copias. Devuelve nil si no hay cómo copiar.
func configuredHubBackups(backup func(context.Context, string) error) (*hubBackups, error) {
	interval, err := config.ParseHubBackupInterval(config.Resolve(config.SyncHubBackupInterval))
	if err != nil {
		return nil, err
	}
	keep, err := config.ParseHubBackupKeep(config.Resolve(config.SyncHubBackupKeep))
	if err != nil {
		return nil, err
	}
	dir, err := config.HubBackupDir()
	if err != nil {
		return nil, err
	}
	if backup == nil {
		return nil, nil
	}
	return &hubBackups{dir: dir, interval: interval, keep: keep, backup: backup,
		now: time.Now, logf: log.Printf}, nil
}

func (b *hubBackups) describe() string {
	if b.interval == 0 {
		return "copias automáticas de hub.db desactivadas (sync_hub_backup_interval=0)"
	}
	return fmt.Sprintf("copias automáticas de hub.db cada %s en %s (se conservan %d)", b.interval, b.dir, b.keep)
}

// start lanza las copias en segundo plano y devuelve la función que las detiene y espera a que
// terminen, para poder cerrar la base después.
func (b *hubBackups) start(ctx context.Context) (stop func()) {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ctx.Err() == nil {
			// El piso de un segundo evita girar sin pausa con un intervalo diminuto.
			wait := min(max(b.tick(ctx), time.Second), hubBackupPoll)
			select {
			case <-ctx.Done():
			case <-time.After(wait):
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}

// tick hace una copia si la última ya venció y devuelve cuánto falta para volver a tocar. Un fallo se
// registra y no borra nada.
func (b *hubBackups) tick(ctx context.Context) time.Duration {
	now := b.now()
	retry := min(b.interval, hubBackupRetry)
	// Acotado a retry: si el reloj retrocede, un retryAt lejano no debe frenar las copias.
	if wait := b.retryAt.Sub(now); wait > 0 && wait <= retry {
		return wait
	}
	fail := func(err error) time.Duration {
		if ctx.Err() == nil {
			b.logf("copia del hub: error: %v", err)
		}
		b.retryAt = now.Add(retry)
		return retry
	}
	copies, err := listHubCopies(b.dir)
	if err != nil {
		return fail(err)
	}
	for _, c := range copies {
		if c.at.After(now.Add(hubClockSlack)) {
			continue // del futuro: contarla dejaría sin copias hasta esa fecha
		}
		if wait := c.at.Add(b.interval).Sub(now); wait > 0 {
			return wait
		}
		break
	}
	dest, err := writeDatedHubCopy(ctx, b.dir, now, b.backup)
	if err != nil {
		return fail(err)
	}
	b.logf("copia del hub creada en %s", dest)
	pruneHubCopies(b.dir, dest, now, b.keep, b.logf)
	return b.interval
}

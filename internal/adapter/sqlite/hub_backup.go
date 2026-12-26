package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	driver "modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"

	"github.com/javierv-dev/kandel/internal/hub"
)

// Copia y restauración de hub.db. La base guarda las memorias y los tokens en claro, así que las
// carpetas se crean con 0700 y los archivos con 0600 (en Windows mandan los permisos de la carpeta).

var errHubInUse = errors.New("el hub está activo (hub.db está en uso): detenlo y vuelve a intentarlo")

// renameHubFile se sustituye en las pruebas para simular un fallo al instalar una restauración.
var renameHubFile = os.Rename

// sqliteSidecars son los archivos que SQLite deja junto a una base.
var sqliteSidecars = []string{"-wal", "-shm", "-journal"}

// BackupHub copia la base del hub en dest, que no debe existir. Sirve con el hub en marcha, también
// desde otro proceso: VACUUM INTO lee el estado de un solo instante sin frenar las escrituras. La
// copia se arma y se comprueba en un temporal; dest solo aparece cuando está completa.
func BackupHub(ctx context.Context, source, dest string) error {
	info, err := os.Stat(source)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return fmt.Errorf("no hay hub.db en %s: esta máquina todavía no usó el hub en modo backup", source)
	case err != nil:
		return fmt.Errorf("hubstore: leer %s: %w", source, err)
	case !info.Mode().IsRegular():
		return fmt.Errorf("hubstore: %s no es un archivo", source)
	}
	if _, err := os.Lstat(dest); err == nil {
		return hubCopyExists(dest)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("hubstore: comprobar el destino %s: %w", dest, err)
	}
	dir := filepath.Dir(dest)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("hubstore: crear la carpeta %s: %w", dir, err)
	}
	tmp, err := emptyTempFile(dir, ".hub-copia-*.tmp")
	if err != nil {
		return err
	}
	defer removeDatabase(tmp)

	db, err := openHubFile(source, 5000)
	if err != nil {
		return err
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, "VACUUM INTO ?", tmp); err != nil {
		return fmt.Errorf("hubstore: copiar %s: %w", source, err)
	}
	if err := verifyHubCopy(ctx, tmp); err != nil {
		return fmt.Errorf("hubstore: la copia de %s salió mal: %w", source, err)
	}
	return publishHubCopy(tmp, dest)
}

// RestoreHub instala la copia backup como target y devuelve dónde quedó el hub.db anterior ("" si no
// había). La copia se valida y se prepara en un temporal, así que SQLite nunca abre el original. El
// hub restaurado lleva un hub_id nuevo: así cada PC vuelve a publicar lo que a la copia le falte.
// Ante cualquier error, el hub.db que había sigue en su sitio.
func RestoreHub(ctx context.Context, backup, target string) (string, error) {
	info, err := os.Stat(backup)
	if err != nil {
		return "", fmt.Errorf("no se puede leer la copia: %w", err)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("la copia %s no es un archivo", backup)
	}
	if current, err := os.Stat(target); err == nil && os.SameFile(info, current) {
		return "", fmt.Errorf("%s es el propio hub.db: elige una copia", backup)
	}
	// Con datos en el -wal o el -journal, el archivo solo no es la base completa.
	for _, suffix := range []string{"-wal", "-journal"} {
		if side, err := os.Stat(backup + suffix); err == nil && side.Size() > 0 {
			return "", fmt.Errorf("la copia tiene al lado %s con datos: no está completa por sí sola; usa una "+
				"creada con `kandel hub backup`", filepath.Base(backup+suffix))
		}
	}

	dir := filepath.Dir(target)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("hubstore: crear la carpeta %s: %w", dir, err)
	}
	tmp, err := emptyTempFile(dir, ".hub-restore-*.tmp")
	if err != nil {
		return "", err
	}
	defer removeDatabase(tmp)
	if err := copyInto(tmp, backup); err != nil {
		return "", err
	}
	if err := prepareRestoredHub(ctx, tmp); err != nil {
		return "", fmt.Errorf("%s no es una copia íntegra del hub: %w", backup, err)
	}

	previous, undo, err := setAsideHub(ctx, target)
	if err != nil {
		return "", err
	}
	if err := renameHubFile(tmp, target); err != nil {
		undo()
		return "", fmt.Errorf("hubstore: instalar la copia: %w", err)
	}
	return previous, nil
}

// openHubFile abre una base existente sin crearla ni cambiarle el modo de journal. busyMillis es
// cuánto espera ante un bloqueo.
func openHubFile(path string, busyMillis int) (*sql.DB, error) {
	// SQLite percent-decodifica la ruta de una URI; además, una ruta de red (//equipo/carpeta)
	// necesita la autoridad vacía delante para que "equipo" no se tome como tal.
	p := strings.NewReplacer("%", "%25", "?", "%3f", "#", "%23", " ", "%20").Replace(filepath.ToSlash(path))
	if strings.HasPrefix(p, "//") {
		p = "//" + p
	}
	db, err := sql.Open("sqlite", fmt.Sprintf("file:%s?mode=rw&_pragma=busy_timeout(%d)", p, busyMillis))
	if err != nil {
		return nil, fmt.Errorf("hubstore: abrir %s: %w", path, err)
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

// checkHubDB comprueba que la base esté íntegra y sea la de un hub (no, p. ej., una kandel.db).
func checkHubDB(ctx context.Context, db *sql.DB) error {
	var result string
	if err := db.QueryRowContext(ctx, "PRAGMA integrity_check(1)").Scan(&result); err != nil {
		return fmt.Errorf("integrity_check: %w", err)
	}
	if result != "ok" {
		return fmt.Errorf("integrity_check: %s", result)
	}
	if _, err := db.ExecContext(ctx, `SELECT ns, token, key, server_seq, op, payload, updated_at, project,
		received_at FROM hub_changes LIMIT 0`); err != nil {
		return fmt.Errorf("no tiene la tabla hub_changes del hub: %w", err)
	}
	return nil
}

// verifyHubCopy comprueba una copia recién hecha y la baja a disco antes de darle su nombre.
func verifyHubCopy(ctx context.Context, path string) error {
	db, err := openHubFile(path, 5000)
	if err != nil {
		return err
	}
	defer db.Close()
	if err := checkHubDB(ctx, db); err != nil {
		return err
	}
	if err := db.Close(); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

// publishHubCopy da a la copia su nombre definitivo sin pisar nada: crear un enlace duro falla si el
// destino existe. Donde no hay enlaces (FAT, algunas carpetas de red) se renombra tras comprobarlo.
func publishHubCopy(tmp, dest string) error {
	err := os.Link(tmp, dest)
	if err == nil {
		return nil // el temporal lo borra quien lo creó
	}
	if errors.Is(err, fs.ErrExist) {
		return hubCopyExists(dest)
	}
	if _, err := os.Lstat(dest); err == nil {
		return hubCopyExists(dest)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("hubstore: comprobar el destino %s: %w", dest, err)
	}
	if err := os.Rename(tmp, dest); err != nil {
		return fmt.Errorf("hubstore: guardar la copia: %w", err)
	}
	return nil
}

// hubCopyExists es el error de un destino ocupado; cumple errors.Is(err, fs.ErrExist).
type hubCopyExists string

func (e hubCopyExists) Error() string {
	return "el destino " + string(e) + " ya existe: elige otro nombre"
}

func (hubCopyExists) Is(target error) bool { return target == fs.ErrExist }

// prepareRestoredHub valida el temporal de una restauración y le pone un hub_id nuevo.
func prepareRestoredHub(ctx context.Context, path string) error {
	db, err := openHubFile(path, 5000)
	if err != nil {
		return err
	}
	defer db.Close()
	// Fuera de WAL, al cerrar no quedan -wal ni -shm: el temporal es la base entera.
	if _, err := db.ExecContext(ctx, "PRAGMA journal_mode=DELETE"); err != nil {
		return err
	}
	if err := checkHubDB(ctx, db); err != nil {
		return err
	}
	// Una copia anterior a hub_meta no tiene la tabla.
	if _, err := db.ExecContext(ctx, hubSchema); err != nil {
		return err
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO hub_meta (key, value) VALUES ('hub_id', ?)
		ON CONFLICT (key) DO UPDATE SET value = excluded.value`, hub.NewID()); err != nil {
		return err
	}
	return db.Close()
}

// consolidateHub vuelca el WAL dentro de hub.db y a la vez detecta un hub activo: salir de WAL exige
// ser la única conexión, así que falla si cualquier proceso tiene la base abierta (el hub en cualquier
// puerto, o una copia en curso), tanto en Windows como en Linux. Consultar el puerto no lo garantiza.
// Una base dañada no es un error: se conserva tal cual.
func consolidateHub(ctx context.Context, path string) error {
	db, err := openHubFile(path, 1000)
	if err != nil {
		return err
	}
	defer db.Close()

	var mode string
	err = db.QueryRowContext(ctx, "PRAGMA journal_mode=DELETE").Scan(&mode)
	var sqliteErr *driver.Error
	if errors.As(err, &sqliteErr) {
		switch sqliteErr.Code() & 0xff { // el byte bajo es el código primario
		case sqlite3.SQLITE_BUSY, sqlite3.SQLITE_LOCKED:
			return errHubInUse
		case sqlite3.SQLITE_CORRUPT, sqlite3.SQLITE_NOTADB:
			return nil
		}
	}
	if err != nil {
		return fmt.Errorf("hubstore: preparar %s: %w", path, err)
	}
	if mode != "delete" {
		return errHubInUse
	}
	return nil
}

// setAsideHub conserva el hub.db actual con un nombre nuevo y aparta sus -wal y -shm, que junto a la
// base restaurada la corromperían. hub.db se copia en vez de moverse para que nunca falte de su sitio.
// undo deshace todo si la instalación falla.
func setAsideHub(ctx context.Context, target string) (previous string, undo func(), err error) {
	undo = func() {}
	_, err = os.Stat(target)
	exists := err == nil
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", undo, fmt.Errorf("hubstore: leer %s: %w", target, err)
	}
	if exists {
		if err := consolidateHub(ctx, target); err != nil {
			return "", undo, err
		}
	}

	name, err := reserveName(filepath.Join(filepath.Dir(target),
		"hub-anterior-"+time.Now().UTC().Format("20060102-150405")))
	if err != nil {
		return "", undo, err
	}
	var moved []string
	undo = func() {
		for _, suffix := range moved {
			_ = os.Rename(name+suffix, target+suffix)
		}
		_ = os.Remove(name)
	}
	if exists {
		if err := copyInto(name, target); err != nil {
			undo()
			return "", func() {}, err
		}
		previous = name
	} else {
		_ = os.Remove(name)
	}
	for _, suffix := range sqliteSidecars {
		err := os.Rename(target+suffix, name+suffix)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			undo()
			return "", func() {}, fmt.Errorf("hubstore: apartar %s: %w", target+suffix, err)
		}
		moved = append(moved, suffix)
	}
	return previous, undo, nil
}

// reserveName crea vacío base.db (o base-2.db, …) sin pisar ningún archivo.
func reserveName(base string) (string, error) {
	name := base + ".db"
	for i := 2; ; i++ {
		f, err := os.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			return name, f.Close()
		}
		if !errors.Is(err, fs.ErrExist) {
			return "", fmt.Errorf("hubstore: crear %s: %w", name, err)
		}
		name = fmt.Sprintf("%s-%d.db", base, i)
	}
}

// emptyTempFile crea un temporal vacío (0600) en dir y devuelve su ruta.
func emptyTempFile(dir, pattern string) (string, error) {
	f, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return "", fmt.Errorf("hubstore: crear un temporal en %s: %w", dir, err)
	}
	return f.Name(), f.Close()
}

// copyInto escribe en dest (que ya existe) el contenido de src y lo baja a disco.
func copyInto(dest, src string) error {
	in, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("hubstore: abrir %s: %w", src, err)
	}
	defer in.Close()
	out, err := os.OpenFile(dest, os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("hubstore: escribir %s: %w", dest, err)
	}
	_, err = io.Copy(out, in)
	if err == nil {
		err = out.Sync()
	}
	if closeErr := out.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return fmt.Errorf("hubstore: copiar %s: %w", src, err)
	}
	return nil
}

// removeDatabase borra un temporal y lo que SQLite haya dejado a su lado.
func removeDatabase(path string) {
	_ = os.Remove(path)
	for _, suffix := range sqliteSidecars {
		_ = os.Remove(path + suffix)
	}
}

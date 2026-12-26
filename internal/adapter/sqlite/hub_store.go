package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"sync"
	"time"

	"github.com/javierv-dev/kandel/internal/hub"
)

// HubStore implementa hub.Store sobre SQLite (puro-Go, CGO=0). Es el almacén del servidor de sync,
// separado por completo de la base de datos de memorias del cliente: guarda una fila por
// (ns, token, key) con una secuencia monótona server_seq por (ns, token). El payload es opaco (BLOB):
// el hub no interpreta el dominio. updated_at se guarda como nanosegundos Unix para comparar LWW sin
// depender del formato de texto.
type HubStore struct {
	db *sql.DB
	// guard es una conexión retenida mientras viva el almacén: así hub.db sigue en uso aunque el
	// pool se quede sin conexiones, y de eso depende que RestoreHub detecte el hub activo.
	guard *sql.Conn
	id    string     // hub_id persistido en hub_meta
	keys  keyedMutex // serializa escrituras por (ns, token) para que el bump de server_seq sea consistente
}

var _ hub.Store = (*HubStore)(nil)

// hubSchema crea las tablas del hub. Genéricas: no conocen qué es una memoria ni una skill.
const hubSchema = `
CREATE TABLE IF NOT EXISTS hub_changes (
    ns          TEXT    NOT NULL,
    token       TEXT    NOT NULL,
    key         TEXT    NOT NULL,
    server_seq  INTEGER NOT NULL,
    op          TEXT    NOT NULL,
    payload     BLOB    NOT NULL,
    updated_at  INTEGER NOT NULL,
    project     TEXT    NOT NULL DEFAULT '',
    received_at INTEGER NOT NULL,
    PRIMARY KEY (ns, token, key)
);
CREATE INDEX IF NOT EXISTS idx_hub_changes_seq ON hub_changes (ns, token, server_seq);
CREATE TABLE IF NOT EXISTS hub_meta (
    key   TEXT PRIMARY KEY,
    value TEXT NOT NULL
);
`

// OpenHubStore abre (o crea) la base de datos del hub en la ruta dada, aplica los PRAGMA y crea el
// esquema. ":memory:" da una base en memoria, útil en pruebas.
func OpenHubStore(ctx context.Context, path string) (*HubStore, error) {
	// Mismo DSN con PRAGMA incorporados que la base del cliente: el hub es un servidor HTTP y por
	// tanto escribe desde varias goroutines a la vez, que es justo el caso donde los PRAGMA
	// aplicados por ExecContext no llegaban a las conexiones nuevas del pool (ver buildDSN).
	sqldb, err := sql.Open("sqlite", buildDSN(path))
	if err != nil {
		return nil, fmt.Errorf("hubstore: abrir %q: %w", path, err)
	}
	if err := sqldb.PingContext(ctx); err != nil {
		sqldb.Close()
		return nil, fmt.Errorf("hubstore: conectar %q: %w", path, err)
	}
	if _, err := sqldb.ExecContext(ctx, hubSchema); err != nil {
		sqldb.Close()
		return nil, fmt.Errorf("hubstore: crear esquema: %w", err)
	}
	id, err := loadHubID(ctx, sqldb)
	if err != nil {
		sqldb.Close()
		return nil, err
	}
	s := &HubStore{db: sqldb, id: id}
	// En ":memory:" cada conexión es una base distinta: no hay archivo que proteger.
	if path != ":memory:" {
		if s.guard, err = holdConn(ctx, sqldb); err != nil {
			sqldb.Close()
			return nil, err
		}
	}
	return s, nil
}

// holdConn aparta una conexión y le hace leer: es la primera lectura la que la engancha al WAL.
func holdConn(ctx context.Context, db *sql.DB) (*sql.Conn, error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, fmt.Errorf("hubstore: retener conexión: %w", err)
	}
	var n int
	if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM hub_meta`).Scan(&n); err != nil {
		conn.Close()
		return nil, fmt.Errorf("hubstore: retener conexión: %w", err)
	}
	return conn, nil
}

// loadHubID devuelve el identificador de la base y lo crea la primera vez (también en un hub.db
// anterior a hub_meta). Inserta y luego lee para que dos aperturas simultáneas obtengan el mismo.
func loadHubID(ctx context.Context, db *sql.DB) (string, error) {
	if _, err := db.ExecContext(ctx,
		`INSERT OR IGNORE INTO hub_meta (key, value) VALUES ('hub_id', ?)`, hub.NewID()); err != nil {
		return "", fmt.Errorf("hubstore: guardar hub_id: %w", err)
	}
	var id string
	if err := db.QueryRowContext(ctx, `SELECT value FROM hub_meta WHERE key = 'hub_id'`).Scan(&id); err != nil {
		return "", fmt.Errorf("hubstore: leer hub_id: %w", err)
	}
	return id, nil
}

// ID devuelve el hub_id de la base.
func (s *HubStore) ID() string { return s.id }

// Close cierra las conexiones.
func (s *HubStore) Close() error {
	if s.guard != nil {
		_ = s.guard.Close() // si ya se cerró, no hay nada que liberar
	}
	return s.db.Close()
}

// Apply aplica el lote con LWW por updated_at. Toma el lock de (ns, token) para leer el server_seq
// máximo una vez y asignar seqs crecientes a las filas efectivamente escritas, dentro de una
// transacción (o entra el lote entero o no entra).
func (s *HubStore) Apply(ctx context.Context, ns, token string, changes []hub.Change) error {
	if len(changes) == 0 {
		return nil
	}
	unlock := s.keys.lock(ns + "\x00" + token)
	defer unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("hubstore: abrir tx: %w", err)
	}
	defer tx.Rollback()

	seq, err := maxSeq(ctx, tx, ns, token)
	if err != nil {
		return err
	}

	now := time.Now().UTC().UnixNano()
	for _, ch := range changes {
		incoming := ch.UpdatedAt.UnixNano()
		var stored int64
		err := tx.QueryRowContext(ctx,
			`SELECT updated_at FROM hub_changes WHERE ns = ? AND token = ? AND key = ?`,
			ns, token, ch.Key).Scan(&stored)
		switch {
		case err == sql.ErrNoRows:
			// fila nueva: se inserta
		case err != nil:
			return fmt.Errorf("hubstore: leer fila %q: %w", ch.Key, err)
		case incoming <= stored:
			continue // LWW: lo guardado es más nuevo o igual → se ignora
		}
		seq++
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO hub_changes (ns, token, key, server_seq, op, payload, updated_at, project, received_at)
             VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
             ON CONFLICT (ns, token, key) DO UPDATE SET
                 server_seq  = excluded.server_seq,
                 op          = excluded.op,
                 payload     = excluded.payload,
                 updated_at  = excluded.updated_at,
                 project     = excluded.project,
                 received_at = excluded.received_at`,
			ns, token, ch.Key, seq, ch.Op, ch.Payload, incoming, ch.Project, now); err != nil {
			return fmt.Errorf("hubstore: escribir fila %q: %w", ch.Key, err)
		}
	}
	return tx.Commit()
}

// Since devuelve hasta limit filas con server_seq > cursor en orden ascendente, el nuevo cursor y si
// quedan más. Si el cursor del cliente supera el mayor server_seq guardado, el hub no puede haberlo
// emitido (se borró hub.db, se restauró un backup viejo o el cliente apunta a otro hub): sirve desde 0 y
// marca Reset, para que el cliente se reponga en vez de quedarse esperando filas que nunca llegarían.
// limit <= 0 sirve todas las filas pendientes.
func (s *HubStore) Since(ctx context.Context, ns, token string, cursor int64, limit int) (hub.Page, error) {
	page := hub.Page{Cursor: cursor}
	if cursor > 0 {
		top, err := maxSeq(ctx, s.db, ns, token)
		if err != nil {
			return hub.Page{}, err
		}
		if cursor > top {
			cursor = 0
			page = hub.Page{Cursor: 0, Reset: true}
		}
	}

	// Se pide una fila de más para saber si quedan otras sin otra consulta.
	sqlLimit := -1 // en SQLite, LIMIT -1 = sin límite
	if limit > 0 {
		sqlLimit = limit + 1
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT key, server_seq, op, payload, updated_at, project
           FROM hub_changes
          WHERE ns = ? AND token = ? AND server_seq > ?
          ORDER BY server_seq ASC
          LIMIT ?`,
		ns, token, cursor, sqlLimit)
	if err != nil {
		return hub.Page{}, fmt.Errorf("hubstore: consultar cambios: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		if limit > 0 && len(page.Changes) == limit {
			page.More = true
			break
		}
		var (
			ch        hub.Change
			seq       int64
			updatedAt int64
		)
		if err := rows.Scan(&ch.Key, &seq, &ch.Op, &ch.Payload, &updatedAt, &ch.Project); err != nil {
			return hub.Page{}, fmt.Errorf("hubstore: escanear fila: %w", err)
		}
		ch.UpdatedAt = time.Unix(0, updatedAt).UTC()
		page.Changes = append(page.Changes, ch)
		if seq > page.Cursor {
			page.Cursor = seq
		}
	}
	if err := rows.Err(); err != nil {
		return hub.Page{}, fmt.Errorf("hubstore: recorrer filas: %w", err)
	}
	return page, nil
}

// maxSeq devuelve el mayor server_seq guardado para (ns, token), o 0 si no hay filas.
func maxSeq(ctx context.Context, q execer, ns, token string) (int64, error) {
	var seq int64
	if err := q.QueryRowContext(ctx,
		`SELECT COALESCE(MAX(server_seq), 0) FROM hub_changes WHERE ns = ? AND token = ?`,
		ns, token).Scan(&seq); err != nil {
		return 0, fmt.Errorf("hubstore: leer server_seq máximo: %w", err)
	}
	return seq, nil
}

// keyedMutex da un lock por clave (aquí, por (ns, token)) para serializar escrituras sin bloquear
// tokens distintos entre sí. Los locks se conservan en el mapa (el conjunto de tokens es acotado).
type keyedMutex struct {
	mu sync.Mutex
	m  map[string]*sync.Mutex
}

// lock toma el lock de la clave y devuelve la función para liberarlo.
func (k *keyedMutex) lock(key string) func() {
	k.mu.Lock()
	if k.m == nil {
		k.m = make(map[string]*sync.Mutex)
	}
	mu, ok := k.m[key]
	if !ok {
		mu = &sync.Mutex{}
		k.m[key] = mu
	}
	k.mu.Unlock()

	mu.Lock()
	return mu.Unlock
}

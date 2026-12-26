package hub

import (
	"bytes"
	"context"
	"fmt"
	"sync"
	"time"
)

// MemoryStore implementa Store solo en RAM: es el almacén del modo puente (`--mode relay`). No
// escribe ningún archivo, así que al apagar el proceso lo guardado desaparece; cada máquina conserva
// sus memorias y las vuelve a publicar al ver un hub_id nuevo. Sigue las mismas reglas que el almacén
// SQLite (LWW, server_seq, paginación y reset).
//
// No se usa SQLite ":memory:" porque cada conexión del pool abriría una base distinta.
type MemoryStore struct {
	id    string
	mu    sync.Mutex
	feeds map[feedID]*memoryFeed
}

var _ Store = (*MemoryStore)(nil)

// feedID separa los historiales por namespace y token.
type feedID struct{ ns, token string }

// memoryFeed es el historial de un (ns, token).
type memoryFeed struct {
	rows map[string]memoryRow
	// order[i] es la key escrita con server_seq i+1. Permite servir desde un cursor sin ordenar; las
	// entradas superadas por una escritura posterior de la misma key se saltan.
	order []string
}

// memoryRow es el estado vigente de una key.
type memoryRow struct {
	seq    int64
	change Change
}

// NewMemoryStore crea un almacén vacío con un hub_id propio.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{id: NewID(), feeds: map[feedID]*memoryFeed{}}
}

// ID devuelve el hub_id de este arranque.
func (s *MemoryStore) ID() string { return s.id }

// Apply aplica el lote con LWW estricto por updated_at, en nanosegundos. El lote entra entero.
func (s *MemoryStore) Apply(ctx context.Context, ns, token string, changes []Change) error {
	if len(changes) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// Se comprueba con el lock tomado: la petición pudo cancelarse mientras esperaba.
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("memorystore: aplicar: %w", err)
	}

	id := feedID{ns, token}
	feed := s.feeds[id]
	if feed == nil {
		feed = &memoryFeed{rows: map[string]memoryRow{}}
		s.feeds[id] = feed
	}
	for _, ch := range changes {
		stored, ok := feed.rows[ch.Key]
		if ok && ch.UpdatedAt.UnixNano() <= stored.change.UpdatedAt.UnixNano() {
			continue // LWW: lo guardado es más nuevo o igual
		}
		// Copia propia: quien llamó puede reutilizar su slice.
		ch.Payload = bytes.Clone(ch.Payload)
		ch.UpdatedAt = time.Unix(0, ch.UpdatedAt.UnixNano()).UTC()
		feed.order = append(feed.order, ch.Key)
		feed.rows[ch.Key] = memoryRow{seq: int64(len(feed.order)), change: ch}
	}
	return nil
}

// Since devuelve hasta limit filas con server_seq > cursor, en orden (limit <= 0: todas). Un cursor
// por delante del historial no salió de este hub: sirve desde 0 y marca Reset.
func (s *MemoryStore) Since(ctx context.Context, ns, token string, cursor int64, limit int) (Page, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return Page{}, fmt.Errorf("memorystore: consultar cambios: %w", err)
	}

	feed := s.feeds[feedID{ns, token}]
	if feed == nil {
		feed = &memoryFeed{}
	}
	page := Page{Cursor: cursor}
	if cursor > int64(len(feed.order)) {
		cursor = 0
		page = Page{Reset: true}
	}
	for i := max(cursor, 0); i < int64(len(feed.order)); i++ {
		row := feed.rows[feed.order[i]]
		if row.seq != i+1 {
			continue // la key se volvió a escribir más adelante
		}
		if limit > 0 && len(page.Changes) == limit {
			page.More = true
			break
		}
		ch := row.change
		ch.Payload = bytes.Clone(ch.Payload)
		page.Changes = append(page.Changes, ch)
		page.Cursor = row.seq
	}
	return page, nil
}

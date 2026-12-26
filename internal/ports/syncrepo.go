package ports

import (
	"context"
	"time"

	"github.com/javierv-dev/kandel/internal/domain"
)

// SyncCursor es lo que este cliente recuerda de un destino de sincronización.
type SyncCursor struct {
	Cursor         int64  // mayor server_seq del hub ya aplicado localmente
	HubID          string // hub al que pertenece Cursor; vacío si es un hub antiguo o aún no se sabe
	PublishedHubID string // hub que ya recibió todas las memorias de esta máquina
}

// SyncRepo gobierna la cola de mutaciones, el cursor del change-feed y los leases. Está aislado del
// resto de repos a propósito: solo lo toca service/sync. La regla de oro es que encolar una mutación
// ocurre en la MISMA transacción que el cambio que la origina (la transacción viaja en el context),
// para que nunca exista un dato sin su mutación.
type SyncRepo interface {
	// EnqueueMutation añade una mutación a la cola. Si el context lleva una transacción abierta
	// por la unidad de trabajo, se encola dentro de ella (atómico con el cambio que la origina).
	EnqueueMutation(ctx context.Context, m domain.SyncMutation) error
	// ListPending devuelve las mutaciones aún sin confirmar para un destino, en orden de Seq,
	// a partir de afterSeq (exclusivo).
	ListPending(ctx context.Context, target string, afterSeq int64, limit int) ([]domain.SyncMutation, error)
	// CountPending cuenta las mutaciones sin confirmar de un destino, agrupadas por entidad.
	CountPending(ctx context.Context, target string) (map[domain.SyncEntity]int, error)
	// PendingMemoryKeys devuelve los sync_id de TODAS las memorias con mutaciones sin confirmar, sin
	// límite: si faltara alguno, un Pull pisaría esa edición local sin avisar.
	PendingMemoryKeys(ctx context.Context, target string) (map[string]bool, error)
	// Ack confirma como replicadas las mutaciones con los Seq indicados.
	Ack(ctx context.Context, target string, seqs []int64) error

	// GetCursor devuelve el estado del cursor del destino. Un destino nuevo devuelve el valor cero
	// (arranque en frío: el Pull traerá el estado actual completo).
	GetCursor(ctx context.Context, target string) (SyncCursor, error)
	// SetCursor guarda el cursor y el hub al que pertenece tras aplicar un Pull. No toca la marca de
	// publicado.
	SetCursor(ctx context.Context, target string, cursor int64, hubID string) error
	// SetPublishedHubID anota qué hub recibió todas las memorias (vacío: ninguno). No toca el cursor.
	SetPublishedHubID(ctx context.Context, target, hubID string) error

	// RecordConflict guarda (upsert por sync_id) un conflicto de edición concurrente detectado en el
	// Pull. Una detección más nueva reemplaza a la anterior de la misma memoria.
	RecordConflict(ctx context.Context, c domain.SyncConflict) error
	// ListConflicts devuelve los conflictos pendientes; project vacío devuelve los de todos los proyectos.
	ListConflicts(ctx context.Context, project string) ([]domain.SyncConflict, error)
	// GetConflict devuelve el conflicto de una memoria, o nil si no hay.
	GetConflict(ctx context.Context, syncID string) (*domain.SyncConflict, error)
	// DeleteConflict elimina el conflicto de una memoria (al resolverlo).
	DeleteConflict(ctx context.Context, syncID string) error
	// CountConflicts cuenta los conflictos pendientes de un proyecto (vacío = todos).
	CountConflicts(ctx context.Context, project string) (int, error)

	// AcquireLease intenta tomar el lease de sincronización de un destino; false si está tomado.
	AcquireLease(ctx context.Context, target, owner string, ttl time.Duration) (bool, error)
	// ReleaseLease libera el lease de un destino si lo posee owner.
	ReleaseLease(ctx context.Context, target, owner string) error
}

// SyncConflictReader es la cara de solo-lectura de los conflictos de edición concurrente, para que el
// ContextService pueda avisar en la bandeja "Salud de memoria" sin depender de todo el SyncRepo.
type SyncConflictReader interface {
	// CountConflicts cuenta los conflictos pendientes de un proyecto (vacío = todos).
	CountConflicts(ctx context.Context, project string) (int, error)
}

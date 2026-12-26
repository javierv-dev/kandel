package ports

import (
	"context"
	"time"

	"github.com/javierv-dev/kandel/internal/domain"
)

// Change es una fila del change-feed: el estado ACTUAL de una entidad lista para replicarse al hub.
// A diferencia de SyncMutation (que es una entrada de cola con su Seq local), Change es lo que viaja
// por la red: identidad + operación + payload + el árbitro de LWW (UpdatedAt). El hub no interpreta
// el payload (no conoce el dominio); solo lo guarda keyed por Key y ordena con su server_seq.
type Change struct {
	Key       string        // sync_id: identidad estable de la entidad
	Op        domain.SyncOp // upsert | delete (delete = tombstone)
	Payload   []byte        // JSON del estado de la entidad (para memoria: domain.Memory completa)
	UpdatedAt time.Time     // reloj del origen; árbitro de LWW en servidor y cliente
	Project   string        // proyecto de origen (para filtrado por enrolamiento; opcional)
}

// PullResponse es lo que devuelve un Pull.
type PullResponse struct {
	Changes []Change
	Cursor  int64  // mayor server_seq servido
	HubID   string // hub que sirvió los cambios; vacío si es un hub antiguo que no se identifica
	Reset   bool   // el hub sirvió desde 0: el cursor enviado no era suyo o cambió a media descarga
}

// SyncClient es el transporte del sync por change-feed: reemplaza a Transport (chunk+manifest). El
// orden vive en el servidor (server_seq) y el cliente solo lleva un cursor por target. El mismo
// cliente sirve para cualquier namespace (memory, skills, …): el hub es genérico.
//
// El par (ns, target) localiza el almacén del hub: ns es la clase de dato (memory, skills) y target
// es el token/namespace del usuario (identifica su slot y autentica). El adaptador HTTP lo traduce a
// la ruta /{ns}/{target}/changes con el token como Bearer.
type SyncClient interface {
	// Push envía las filas cambiadas; el servidor aplica LWW por UpdatedAt y asigna server_seq.
	// Devuelve el hub_id que las recibió (vacío con un hub antiguo). Un lote vacío es un no-op: no
	// viaja nada y el hub_id queda vacío.
	Push(ctx context.Context, ns, target string, changes []Change) (hubID string, err error)
	// Pull devuelve las filas con server_seq > cursor. Con cursor 0 devuelve el estado actual completo
	// (arranque en frío). hubID es el hub al que pertenece el cursor (vacío: no se sabe).
	//
	// Si el cursor no es de ese hub (otro identificador, o iba por delante de su historial), el hub
	// sirve desde 0 con Reset. Un hub antiguo solo detecta lo segundo, y Cursor queda MENOR que cursor.
	Pull(ctx context.Context, ns, target string, cursor int64, hubID string) (PullResponse, error)
	// Ping comprueba que el hub responde, sin token ni datos (diagnóstico de conexión). mode es el modo
	// que informa el hub; vacío si es un hub anterior que no lo informa.
	Ping(ctx context.Context) (mode string, err error)
}

package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"sync"
	"time"

	"github.com/javierv-dev/kandel/internal/domain"
	"github.com/javierv-dev/kandel/internal/ports"
)

// pushBatchLimit acota cuántas mutaciones se drenan de la cola en un Push.
const pushBatchLimit = 500

// syncNamespaceMemory es el namespace del hub para las memorias. El transporte es genérico: otras
// clases (skills, …) usarían otro namespace con el mismo cliente.
const syncNamespaceMemory = "memory"

// SyncService orquesta la sincronización local-first por change-feed contra el hub. La cola de
// mutaciones (SyncRepo) es la fuente de verdad de lo que falta subir; el cursor recuerda hasta dónde
// se ha bajado. Push manda el estado ACTUAL de las memorias cambiadas y el hub arbitra por LWW
// (updated_at); Pull trae lo ajeno y lo aplica con el mismo guard LWW del lado cliente, de forma
// idempotente por sync_id.
type SyncService struct {
	sync     ports.SyncRepo
	client   ports.SyncClient
	memories ports.MemoryRepo
	uow      ports.UnitOfWork

	// queueTarget es la clave de partición LOCAL de la cola de mutaciones (y del cursor/lease). Es un
	// valor fijo del cliente (defaultSyncTarget), el MISMO con el que los productores encolan
	// (memory/prompt/session Service). NO es el token del hub: confundir ambos hacía que ListPending no
	// encontrara nada y Push fuera un no-op silencioso cuando el token no era "remote".
	queueTarget string
	// hubToken es el token/namespace del usuario en el hub (viaja como Bearer y en la ruta). Solo lo usa
	// el transporte (client.Push/Pull); puede diferir del queueTarget sin romper el drenaje de la cola.
	hubToken string
	// cursorKey es la clave LOCAL del cursor del change-feed. Depende del hub (URL + token): el cursor es
	// un server_seq de UN hub concreto, así que apuntar a otro hub (o cambiar de token) arranca de cero en
	// vez de arrastrar un cursor ajeno que haría saltarse filas. Sin URL configurada (pruebas) usa
	// queueTarget, el comportamiento histórico.
	cursorKey string

	// autoMu serializa los disparos AUTOMÁTICOS (timer del daemon + hooks). Si ya hay uno corriendo,
	// el siguiente se omite en vez de encolarse (§13.3 del plan). No afecta a los caminos manuales
	// (CLI/MCP), que llaman a Push/Pull directo: el usuario que pide un sync explícito lo espera.
	autoMu sync.Mutex
}

// NewSyncService construye el servicio. hubToken es el token/namespace del usuario en el hub (Bearer);
// vacío deja el transporte sin destino (el sync se rechaza antes, en la capa de entrada, si no está
// configurado). La partición local de la cola es fija (defaultSyncTarget) y no depende del token: así
// el token puede ser cualquier secreto sin desalinear la cola con la que llenan los productores.
func NewSyncService(sync ports.SyncRepo, client ports.SyncClient, memories ports.MemoryRepo, uow ports.UnitOfWork, hubToken string, opts ...SyncOption) *SyncService {
	s := &SyncService{sync: sync, client: client, memories: memories, uow: uow,
		queueTarget: defaultSyncTarget, hubToken: hubToken, cursorKey: defaultSyncTarget}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// SyncOption configura un SyncService opcionalmente.
type SyncOption func(*SyncService)

// WithSyncHubURL fija la URL del hub para derivar la clave del cursor (ver cursorKey). El token no se
// guarda en claro: la clave es un hash corto de (URL normalizada, token).
func WithSyncHubURL(hubURL string) SyncOption {
	return func(s *SyncService) {
		u := strings.TrimRight(strings.TrimSpace(hubURL), "/")
		if u == "" {
			return
		}
		sum := sha256.Sum256([]byte(strings.ToLower(u) + "\n" + s.hubToken))
		s.cursorKey = "hub:" + hex.EncodeToString(sum[:8])
	}
}

// PushResult resume un Push.
type PushResult struct {
	Count int // número de filas (memorias) enviadas al hub
}

// Push drena las mutaciones pendientes, arma una fila por sync_id con el ESTADO ACTUAL de cada memoria
// y la manda al hub. Tras un envío correcto confirma (Ack) el lote. Es seguro reejecutar: el hub aplica
// LWW por updated_at, así que reenviar una fila igual o más vieja no hace daño.
//
// La cola se drena en lotes de pushBatchLimit hasta vaciarla, en un bucle: con más pendientes que el
// tope de lote, un solo Push las sube TODAS (antes hacía falta reejecutar varias veces). Cada vuelta
// confirma su lote, así que la cola encoge y el bucle termina.
//
// Solo se replican memorias (como en el modelo anterior). Las mutaciones de otras entidades
// (sesiones, prompts) se drenan igual para no dejar la cola creciendo, pero no viajan: su sync se
// abordaría en otro namespace más adelante.
func (s *SyncService) Push(ctx context.Context) (PushResult, error) {
	total := 0
	for {
		pending, err := s.sync.ListPending(ctx, s.queueTarget, 0, pushBatchLimit)
		if err != nil {
			return PushResult{}, err
		}
		if len(pending) == 0 {
			break
		}
		sent, err := s.pushBatch(ctx, pending)
		if err != nil {
			return PushResult{}, err
		}
		total += sent
		// Lote parcial: no quedan más pendientes que drenar, evita una consulta de más.
		if len(pending) < pushBatchLimit {
			break
		}
	}
	return PushResult{Count: total}, nil
}

// pushBatch colapsa un lote de mutaciones a una fila por sync_id (el estado ACTUAL de cada memoria),
// lo manda al hub y confirma (Ack) los seqs del lote. Devuelve cuántas filas se enviaron.
func (s *SyncService) pushBatch(ctx context.Context, pending []domain.SyncMutation) (int, error) {
	// Colapsa la cola a una entrada por sync_id (la última gana), en orden de primera aparición.
	var order []string
	seen := map[string]bool{}
	project := map[string]string{}
	occurred := map[string]domain.SyncMutation{}
	seqs := make([]int64, 0, len(pending))
	for _, m := range pending {
		seqs = append(seqs, m.Seq)
		if m.Entity != domain.SyncEntityMemory {
			continue
		}
		if !seen[m.EntityKey] {
			seen[m.EntityKey] = true
			order = append(order, m.EntityKey)
		}
		project[m.EntityKey] = m.Project
		occurred[m.EntityKey] = m
	}

	changes := make([]ports.Change, 0, len(order))
	for _, key := range order {
		cur, err := s.memories.GetBySyncID(ctx, key)
		if err != nil {
			return 0, err
		}
		if cur == nil {
			// La memoria ya no está viva (borrada o nunca existió): manda un tombstone. El updated_at
			// del borrado es el de la mutación que lo originó, para que el LWW lo arbitre bien.
			changes = append(changes, ports.Change{
				Key:       key,
				Op:        domain.SyncOpDelete,
				Payload:   []byte("{}"),
				UpdatedAt: occurred[key].OccurredAt,
				Project:   project[key],
			})
			continue
		}
		payload, err := marshalMemoryPayload(*cur)
		if err != nil {
			return 0, err
		}
		changes = append(changes, ports.Change{
			Key:       key,
			Op:        domain.SyncOpUpsert,
			Payload:   payload,
			UpdatedAt: cur.UpdatedAt,
			Project:   cur.Project,
		})
	}

	if err := s.client.Push(ctx, syncNamespaceMemory, s.hubToken, changes); err != nil {
		return 0, err
	}
	if err := s.sync.Ack(ctx, s.queueTarget, seqs); err != nil {
		return 0, err
	}
	return len(changes), nil
}

// PullResult resume un Pull.
type PullResult struct {
	Applied     int   // número de filas aplicadas localmente
	Conflicts   int   // filas NO aplicadas por edición concurrente (quedan en la bandeja de conflictos)
	SchemaDrift int   // memorias aplicadas que traían campos desconocidos de una versión más nueva (se preservan)
	NewCursor   int64 // cursor tras el Pull
	// HubReset indica que el hub perdió su historial respecto de lo que este cliente ya había bajado
	// (hub.db borrado o restaurado de un backup). Lo ya subido desde aquí puede faltar en el hub: hay que
	// volver a publicarlo (Sync lo hace solo; ver FullPush).
	HubReset bool
}

// Pull pide al hub las filas con server_seq mayor al cursor local y las aplica de forma idempotente
// por sync_id, con guard LWW (solo pisa si el entrante es más nuevo). El apply y el avance del cursor
// van en una sola transacción: o entra el lote entero y el cursor avanza, o no cambia nada.
//
// Aviso de edición concurrente (§6.5): si llega una fila para una memoria que localmente tiene una
// mutación PENDIENTE (sin subir), no se aplica a ciegas —no se pisa el disco—; se guarda en la bandeja
// de conflictos para que el usuario decida. El cursor avanza igual (la fila queda en la bandeja, no se
// pierde).
func (s *SyncService) Pull(ctx context.Context) (PullResult, error) {
	cursor, err := s.sync.GetCursor(ctx, s.cursorKey)
	if err != nil {
		return PullResult{}, err
	}
	pendingKeys, err := s.pendingMemoryKeys(ctx)
	if err != nil {
		return PullResult{}, err
	}
	changes, newCursor, err := s.client.Pull(ctx, syncNamespaceMemory, s.hubToken, cursor)
	if err != nil {
		return PullResult{}, err
	}

	// Un pull normal nunca devuelve un cursor menor que el enviado: si pasa, el hub avisó que nuestro
	// cursor iba por delante de su historial (hub reiniciado o restaurado) y sirvió desde 0.
	result := PullResult{NewCursor: newCursor, HubReset: newCursor < cursor}
	err = s.uow.Do(ctx, func(ctx context.Context) error {
		for _, ch := range changes {
			if pendingKeys[ch.Key] {
				// Pendiente local + fila remota en la misma memoria. Solo es edición concurrente REAL si
				// la remota ganaría el LWW (es más nueva que lo local); si no, es el eco de nuestro propio
				// push (misma fila que acabamos de subir) o una fila más vieja: no es conflicto. Sin este
				// guard, un push+pull seguidos generaban un "conflicto" espurio sobre lo recién subido.
				overwrite, err := s.wouldOverwrite(ctx, ch)
				if err != nil {
					return err
				}
				if overwrite {
					// No se pisa el disco; se guarda para que el usuario resuelva.
					if err := s.sync.RecordConflict(ctx, domain.SyncConflict{
						SyncID: ch.Key, Project: ch.Project, IncomingOp: ch.Op,
						Incoming: ch.Payload, IncomingAt: ch.UpdatedAt,
					}); err != nil {
						return err
					}
					result.Conflicts++
					continue
				}
				// Eco o fila vieja: cae a applyChange, que la salta por LWW (no-op).
			}
			applied, drift, err := s.applyChange(ctx, ch, false)
			if err != nil {
				return err
			}
			if applied {
				result.Applied++
				if drift {
					result.SchemaDrift++
				}
			}
		}
		return s.sync.SetCursor(ctx, s.cursorKey, newCursor)
	})
	if err != nil {
		return PullResult{}, err
	}
	return result, nil
}

// AutoPush corre Push bajo el guard de exclusión de los disparos automáticos: si ya hay un auto-sync
// (push o pull) en curso, lo omite y devuelve skipped=true en vez de encolarse. Lo usan el timer del
// daemon y el disparo del Stop hook, donde solapar syncs no aporta (la cola es la verdad; el siguiente
// tick reintenta). El resultado sin pendientes es un no-op barato.
func (s *SyncService) AutoPush(ctx context.Context) (res PushResult, skipped bool, err error) {
	if !s.autoMu.TryLock() {
		return PushResult{}, true, nil
	}
	defer s.autoMu.Unlock()
	res, err = s.Push(ctx)
	return res, false, err
}

// AutoPull corre Pull bajo el mismo guard que AutoPush (comparten autoMu, así push y pull automáticos
// no se solapan). Lo dispara el hook SessionStart para traer lo ajeno al empezar. skipped=true si ya
// había un auto-sync corriendo.
func (s *SyncService) AutoPull(ctx context.Context) (res PullResult, skipped bool, err error) {
	if !s.autoMu.TryLock() {
		return PullResult{}, true, nil
	}
	defer s.autoMu.Unlock()
	res, err = s.Pull(ctx)
	if err == nil && res.HubReset {
		// El hub perdió su historial: se vuelve a publicar todo para que las otras máquinas lo reciban.
		_, err = s.FullPush(ctx)
	}
	return res, false, err
}

// wouldOverwrite indica si la fila entrante ganaría el guard LWW contra el estado local (es decir, si
// applyChange la aplicaría). Espeja esa comparación sin tocar el disco: la usa Pull para decidir si una
// fila remota, cuando hay una mutación local pendiente para la misma memoria, es una edición concurrente
// real (remota más nueva) o solo el eco de nuestro propio push (misma fila o más vieja).
func (s *SyncService) wouldOverwrite(ctx context.Context, ch ports.Change) (bool, error) {
	existing, err := s.memories.GetBySyncIDAny(ctx, ch.Key)
	if err != nil {
		return false, err
	}
	if existing == nil {
		// No hay local: un upsert entrante crearía; un delete entrante es no-op.
		return ch.Op != domain.SyncOpDelete, nil
	}
	if ch.Op == domain.SyncOpDelete {
		// Borrar algo ya borrado es no-op.
		return !existing.IsDeleted() && existing.UpdatedAt.Before(ch.UpdatedAt), nil
	}
	incoming, err := unmarshalMemoryPayload(ch.Payload)
	if err != nil {
		return false, err
	}
	if existing.IsDeleted() {
		return newerThanDeletion(incoming.UpdatedAt, *existing), nil
	}
	return incoming.UpdatedAt.After(existing.UpdatedAt), nil
}

// newerThanDeletion indica si una edición remota fechada en at es posterior a la memoria local borrada
// (a su última edición Y a su borrado): solo entonces es una edición nueva hecha en otra máquina que
// merece revivir la memoria. Si no, es la versión vieja que se borró aquí y debe seguir borrada.
func newerThanDeletion(at time.Time, deleted domain.Memory) bool {
	if !at.After(deleted.UpdatedAt) {
		return false
	}
	return deleted.DeletedAt == nil || at.After(*deleted.DeletedAt)
}

// pendingMemoryKeys devuelve el conjunto de sync_id de memorias con una mutación local sin subir. Es
// la señal barata de edición concurrente: si un cambio remoto llega para una de estas keys, ambos
// lados tocaron la misma memoria.
func (s *SyncService) pendingMemoryKeys(ctx context.Context) (map[string]bool, error) {
	pending, err := s.sync.ListPending(ctx, s.queueTarget, 0, pushBatchLimit)
	if err != nil {
		return nil, err
	}
	keys := make(map[string]bool)
	for _, m := range pending {
		if m.Entity == domain.SyncEntityMemory {
			keys[m.EntityKey] = true
		}
	}
	return keys, nil
}

// ListConflicts devuelve los conflictos de edición concurrente pendientes (todos los proyectos).
func (s *SyncService) ListConflicts(ctx context.Context) ([]domain.SyncConflict, error) {
	return s.sync.ListConflicts(ctx, "")
}

// ResolveConflict cierra un conflicto de edición concurrente. Con takeRemote aplica la fila remota
// guardada (forzando, aunque su updated_at sea más viejo: es decisión explícita del usuario) y borra
// el conflicto. Sin takeRemote conserva la versión local y solo descarta la remota de la bandeja.
//
// Límite honesto: al conservar la local, si su updated_at es más viejo que el del hub, el próximo Push
// no la propagará (el hub arbitra por LWW). Localmente sí se conserva.
func (s *SyncService) ResolveConflict(ctx context.Context, syncID string, takeRemote bool) error {
	c, err := s.sync.GetConflict(ctx, syncID)
	if err != nil {
		return err
	}
	if c == nil {
		return nil // ya resuelto o inexistente: idempotente
	}
	return s.uow.Do(ctx, func(ctx context.Context) error {
		if takeRemote {
			if _, _, err := s.applyChange(ctx, ports.Change{
				Key: c.SyncID, Op: c.IncomingOp, Payload: c.Incoming, UpdatedAt: c.IncomingAt, Project: c.Project,
			}, true); err != nil {
				return err
			}
		}
		return s.sync.DeleteConflict(ctx, syncID)
	})
}

// applyChange aplica una fila entrante al estado local con guard LWW. Devuelve applied=true si
// aplicó algo y schemaDrift=true si traía campos desconocidos de una versión más nueva (que se
// preservan en UnknownFields). Solo trata memorias (las demás clases se ignoran sin error). El
// apply esquiva MemoryService.Save a propósito (import atómico, sin embeber ni juzgar en el camino):
// el backfill recalcula el vector y el barrido de conflictos corre después. Por eso, para tipos
// normativo/factual, fuerza ConflictChecked=false al importar, así el barrido del destino re-evalúa
// la memoria importada contra las suyas (fix §6.4 del plan).
//
// force omite el guard LWW: lo usa la resolución de conflictos "tomar la remota", donde el usuario
// decide aplicar la fila remota aunque su updated_at sea más viejo.
func (s *SyncService) applyChange(ctx context.Context, ch ports.Change, force bool) (applied bool, schemaDrift bool, err error) {
	// Incluye las borradas: sin esto, una fila remota de una memoria que se borró AQUÍ no encontraba
	// nada vivo y se insertaba de nuevo (la memoria borrada "resucitaba" en cada pull desde 0).
	existing, err := s.memories.GetBySyncIDAny(ctx, ch.Key)
	if err != nil {
		return false, false, err
	}

	if ch.Op == domain.SyncOpDelete {
		if existing == nil || existing.IsDeleted() {
			return false, false, nil // ya no está: idempotente
		}
		if !force && !existing.UpdatedAt.Before(ch.UpdatedAt) {
			return false, false, nil // guard LWW: lo local es igual o más nuevo → no se borra
		}
		return true, false, s.memories.SoftDelete(ctx, existing.ID)
	}

	incoming, err := unmarshalMemoryPayload(ch.Payload)
	if err != nil {
		return false, false, err
	}
	drift := len(incoming.UnknownFields) > 0
	incoming.SyncID = ch.Key
	// La sesión es contexto LOCAL de la máquina de origen: su id no existe en el destino y viola la FK
	// memories.session_id → sessions.id al importar. No tiene significado cross-máquina, así que se
	// descarta (solo se replica el namespace de memorias, no las sesiones).
	incoming.SessionID = ""
	forceRecheck(&incoming)

	if existing != nil && existing.IsDeleted() {
		if !force && !newerThanDeletion(incoming.UpdatedAt, *existing) {
			return false, false, nil // la versión remota es la que se borró aquí (o más vieja): sigue borrada
		}
		// Edición remota posterior al borrado local: se revive la fila y se le aplica el entrante.
		if err := s.memories.Restore(ctx, existing.ID); err != nil {
			return false, false, err
		}
		incoming.ID = existing.ID
		_, err := s.memories.Update(ctx, existing.ID, incoming)
		return true, drift, err
	}
	if existing != nil {
		if !force && !incoming.UpdatedAt.After(existing.UpdatedAt) {
			return false, false, nil // guard LWW: lo local es igual o más nuevo → no se pisa
		}
		incoming.ID = existing.ID // conserva el id local; el resto se reemplaza con el entrante
		_, err := s.memories.Update(ctx, existing.ID, incoming)
		return true, drift, err
	}
	// Memoria nueva: el id lo asigna el repo local (el del payload es de la máquina origen).
	incoming.ID = 0
	_, err = s.memories.Add(ctx, incoming)
	return true, drift, err
}

// forceRecheck marca la memoria importada como no-verificada para que el barrido de conflictos del
// destino la vuelva a evaluar. Solo aplica a tipos normativo/factual (los que participan en la
// detección); el resto no la necesita.
func forceRecheck(m *domain.Memory) {
	if m.Type.IsNormative() || m.Type.IsFactual() {
		m.ConflictChecked = false
	}
}

// fullPushPage es cuántas memorias se publican por lote en FullPush (igual que el lote de Push).
const fullPushPage = pushBatchLimit

// FullPush publica en el hub el estado ACTUAL de TODAS las memorias con sync_id (vivas como upsert,
// borradas como tombstone), sin mirar la cola. Es la reposición para los casos en que la cola no basta:
// memorias anteriores a la cola o cuyas mutaciones ya se purgaron, un hub nuevo o un hub que perdió su
// historial. Es idempotente: el hub arbitra por LWW, así que reenviar lo que ya tiene no cambia nada.
func (s *SyncService) FullPush(ctx context.Context) (PushResult, error) {
	total := 0
	after := ""
	for {
		page, err := s.memories.ListForSync(ctx, after, fullPushPage)
		if err != nil {
			return PushResult{}, err
		}
		if len(page) == 0 {
			break
		}
		changes := make([]ports.Change, 0, len(page))
		for _, m := range page {
			after = m.SyncID
			if m.IsDeleted() {
				at := m.UpdatedAt
				if m.DeletedAt != nil && m.DeletedAt.After(at) {
					at = *m.DeletedAt
				}
				changes = append(changes, ports.Change{
					Key: m.SyncID, Op: domain.SyncOpDelete, Payload: []byte("{}"), UpdatedAt: at, Project: m.Project,
				})
				continue
			}
			payload, err := marshalMemoryPayload(m)
			if err != nil {
				return PushResult{}, err
			}
			changes = append(changes, ports.Change{
				Key: m.SyncID, Op: domain.SyncOpUpsert, Payload: payload, UpdatedAt: m.UpdatedAt, Project: m.Project,
			})
		}
		if err := s.client.Push(ctx, syncNamespaceMemory, s.hubToken, changes); err != nil {
			return PushResult{}, err
		}
		total += len(changes)
		if len(page) < fullPushPage {
			break
		}
	}
	return PushResult{Count: total}, nil
}

// SyncOptions elige qué hace Sync.
type SyncOptions struct {
	Push bool // subir lo local (cola de mutaciones)
	Pull bool // bajar lo ajeno
	// Full fuerza la reposición completa: publica todas las memorias (FullPush) y baja el feed entero
	// desde 0. Implica Push y Pull.
	Full bool
}

// SyncReport resume un Sync.
type SyncReport struct {
	Pushed int        // filas subidas desde la cola
	Pull   PullResult // resultado del pull (si se hizo)
	// FullPushed son las memorias publicadas por la reposición completa (0 si no hubo).
	FullPushed int
	// FullReason explica por qué hubo reposición completa: "pedida" (--full), "primer sync con este hub"
	// o "el hub perdió su historial". Vacío si no la hubo.
	FullReason string
}

// Sync es el sync MANUAL completo (CLI y MCP): sube la cola, baja lo ajeno y se repone solo cuando hace
// falta. La reposición completa (FullPush) ocurre:
//   - si se pide (Full),
//   - en el PRIMER sync contra este hub (cursor 0): la cola solo tiene lo cambiado desde que existe, así
//     que sin esto las memorias más viejas nunca llegarían al hub,
//   - si el hub avisa que perdió su historial (HubReset): lo ya confirmado desde aquí puede faltarle.
//
// En el primer sync la reposición va ANTES del pull, así el pull ya trae el cursor que cubre lo recién
// publicado y el siguiente sync no se cree "primero" otra vez.
func (s *SyncService) Sync(ctx context.Context, opts SyncOptions) (SyncReport, error) {
	if opts.Full {
		opts.Push, opts.Pull = true, true
	}
	var rep SyncReport
	if opts.Push {
		res, err := s.Push(ctx)
		if err != nil {
			return rep, err
		}
		rep.Pushed = res.Count
	}

	cursor, err := s.sync.GetCursor(ctx, s.cursorKey)
	if err != nil {
		return rep, err
	}
	switch {
	case opts.Full:
		rep.FullReason = "pedida"
	case opts.Push && opts.Pull && cursor == 0:
		rep.FullReason = "primer sync con este hub"
	}
	if rep.FullReason != "" {
		if opts.Full {
			// Bajar el feed entero de nuevo: repara memorias que falten aquí aunque el cursor diga lo contrario.
			if err := s.sync.SetCursor(ctx, s.cursorKey, 0); err != nil {
				return rep, err
			}
		}
		res, err := s.FullPush(ctx)
		if err != nil {
			return rep, err
		}
		rep.FullPushed = res.Count
	}

	if !opts.Pull {
		return rep, nil
	}
	pull, err := s.Pull(ctx)
	if err != nil {
		return rep, err
	}
	rep.Pull = pull
	if pull.HubReset && opts.Push && rep.FullReason == "" {
		rep.FullReason = "el hub perdió su historial"
		res, err := s.FullPush(ctx)
		if err != nil {
			return rep, err
		}
		rep.FullPushed = res.Count
	}
	return rep, nil
}

// SyncStatus es la foto del estado del sync para diagnóstico (`kandel sync status`).
type SyncStatus struct {
	PendingMemories int   // mutaciones de memorias sin subir
	PendingOther    int   // mutaciones de otras entidades (sesiones, prompts): se drenan pero no viajan
	Cursor          int64 // último server_seq del hub aplicado aquí (0 = nunca se bajó de este hub)
	Conflicts       int   // ediciones concurrentes pendientes de resolver
	HubErr          error // nil si el hub respondió al ping
}

// Status reúne el estado local del sync y comprueba que el hub responda. Un hub caído no es error de
// Status: se informa en HubErr para que el diagnóstico muestre todo lo demás.
func (s *SyncService) Status(ctx context.Context) (SyncStatus, error) {
	var st SyncStatus
	counts, err := s.sync.CountPending(ctx, s.queueTarget)
	if err != nil {
		return st, err
	}
	for entity, n := range counts {
		if entity == domain.SyncEntityMemory {
			st.PendingMemories += n
		} else {
			st.PendingOther += n
		}
	}
	if st.Cursor, err = s.sync.GetCursor(ctx, s.cursorKey); err != nil {
		return st, err
	}
	if st.Conflicts, err = s.sync.CountConflicts(ctx, ""); err != nil {
		return st, err
	}
	st.HubErr = s.client.Ping(ctx)
	return st, nil
}

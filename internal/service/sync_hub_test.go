package service

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/javierv-dev/kandel/internal/domain"
	"github.com/javierv-dev/kandel/internal/ports"
)

// deletedMemory arma una memoria borrada localmente: editada en edited y borrada en deleted.
func deletedMemory(syncID string, edited, deleted time.Time) domain.Memory {
	return domain.Memory{
		SyncID: syncID, Type: domain.TypeDiscovery, Scope: domain.ScopeProject,
		Title: "borrada", Content: "c", UpdatedAt: edited, DeletedAt: &deleted,
	}
}

func TestPullNoResucitaMemoriaBorradaLocalmente(t *testing.T) {
	ctx := context.Background()
	obs := newFakeObs()
	edited := time.Unix(1700000000, 0).UTC()
	obs.Add(ctx, deletedMemory("mem-a", edited, edited.Add(time.Minute)))

	// El hub sirve la versión que se borró aquí (misma updated_at): debe seguir borrada.
	same := domain.Memory{SyncID: "mem-a", Type: domain.TypeDiscovery, Scope: domain.ScopeProject, Title: "borrada", Content: "c", UpdatedAt: edited}
	client := &fakeClient{pullChanges: []ports.Change{changeFor(same)}, pullCursor: 1}
	res, err := newSyncService(newQueueSync(), client, obs).Pull(ctx)
	if err != nil {
		t.Fatalf("Pull: %v", err)
	}
	if res.Applied != 0 {
		t.Errorf("la versión borrada aquí no debe reaplicarse: %+v", res)
	}
	if m, _ := obs.GetBySyncID(ctx, "mem-a"); m != nil {
		t.Errorf("la memoria borrada resucitó: %+v", m)
	}
	if len(obs.items) != 1 {
		t.Errorf("no debe insertarse una fila nueva con el mismo sync_id: hay %d filas", len(obs.items))
	}
}

func TestPullReviveConEdicionPosteriorAlBorrado(t *testing.T) {
	ctx := context.Background()
	obs := newFakeObs()
	edited := time.Unix(1700000000, 0).UTC()
	deleted := edited.Add(time.Minute)
	id, _ := obs.Add(ctx, deletedMemory("mem-a", edited, deleted))

	// Otra máquina la editó DESPUÉS del borrado local: la edición gana y la memoria vuelve.
	newer := domain.Memory{SyncID: "mem-a", Type: domain.TypeDiscovery, Scope: domain.ScopeProject, Title: "editada allá", Content: "c", UpdatedAt: deleted.Add(time.Hour)}
	client := &fakeClient{pullChanges: []ports.Change{changeFor(newer)}, pullCursor: 1}
	res, err := newSyncService(newQueueSync(), client, obs).Pull(ctx)
	if err != nil {
		t.Fatalf("Pull: %v", err)
	}
	if res.Applied != 1 {
		t.Fatalf("la edición posterior al borrado debe aplicarse: %+v", res)
	}
	m, _ := obs.GetBySyncID(ctx, "mem-a")
	if m == nil || m.Title != "editada allá" || m.ID != id {
		t.Fatalf("debe revivir la MISMA fila con el contenido remoto: %+v", m)
	}
}

func TestPullDeleteSobreBorradaEsNoOp(t *testing.T) {
	ctx := context.Background()
	obs := newFakeObs()
	edited := time.Unix(1700000000, 0).UTC()
	obs.Add(ctx, deletedMemory("mem-a", edited, edited.Add(time.Minute)))

	tomb := ports.Change{Key: "mem-a", Op: domain.SyncOpDelete, Payload: []byte("{}"), UpdatedAt: edited.Add(time.Hour)}
	res, err := newSyncService(newQueueSync(), &fakeClient{pullChanges: []ports.Change{tomb}, pullCursor: 1}, obs).Pull(ctx)
	if err != nil {
		t.Fatalf("Pull: %v", err)
	}
	if res.Applied != 0 {
		t.Errorf("borrar lo ya borrado es no-op: %+v", res)
	}
}

func TestPullDetectaHubReset(t *testing.T) {
	ctx := context.Background()
	q := newQueueSync()
	q.SetCursor(ctx, "remote", 9, "")
	// El hub devuelve un cursor MENOR que el enviado: perdió su historial.
	res, err := newSyncService(q, &fakeClient{pullCursor: 3}, newFakeObs()).Pull(ctx)
	if err != nil {
		t.Fatalf("Pull: %v", err)
	}
	if !res.HubReset {
		t.Fatalf("cursor devuelto < enviado debe marcar HubReset: %+v", res)
	}
	if got, _ := q.GetCursor(ctx, "remote"); got.Cursor != 3 {
		t.Errorf("el cursor debe realinearse al del hub (3), quedó %d", got.Cursor)
	}
}

func TestSyncPrimerSyncPublicaTodo(t *testing.T) {
	ctx := context.Background()
	obs := newFakeObs()
	at := time.Unix(1700000000, 0).UTC()
	// Memorias SIN mutación en cola (anteriores a la cola o ya purgadas): solo FullPush las publica.
	obs.Add(ctx, domain.Memory{SyncID: "mem-a", Type: domain.TypeDecision, Scope: domain.ScopeProject, Title: "viva", Content: "c", UpdatedAt: at})
	obs.Add(ctx, deletedMemory("mem-b", at, at.Add(time.Minute)))
	client := &fakeClient{pullCursor: 2}

	rep, err := newSyncService(newQueueSync(), client, obs).Sync(ctx, SyncOptions{Push: true, Pull: true})
	if err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if rep.FullPushed != 2 || rep.FullReason != "primer sync con este hub" {
		t.Fatalf("el primer sync debe publicar todo: %+v", rep)
	}
	if len(client.pushed) != 1 || len(client.pushed[0]) != 2 {
		t.Fatalf("se esperaba un lote de 2 filas, vino %+v", client.pushed)
	}
	byKey := map[string]ports.Change{}
	for _, ch := range client.pushed[0] {
		byKey[ch.Key] = ch
	}
	if byKey["mem-a"].Op != domain.SyncOpUpsert {
		t.Errorf("la viva debe viajar como upsert: %+v", byKey["mem-a"])
	}
	tomb := byKey["mem-b"]
	if tomb.Op != domain.SyncOpDelete || !tomb.UpdatedAt.Equal(at.Add(time.Minute)) {
		t.Errorf("la borrada debe viajar como tombstone fechado en su borrado: %+v", tomb)
	}
}

func TestSyncConCursorNoRepone(t *testing.T) {
	ctx := context.Background()
	obs := newFakeObs()
	obs.Add(ctx, domain.Memory{SyncID: "mem-a", Type: domain.TypeDecision, Scope: domain.ScopeProject, Title: "viva", Content: "c", UpdatedAt: time.Unix(1700000000, 0).UTC()})
	q := newQueueSync()
	q.SetCursor(ctx, "remote", 5, "")
	client := &fakeClient{pullCursor: 5}

	rep, err := newSyncService(q, client, obs).Sync(ctx, SyncOptions{Push: true, Pull: true})
	if err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if rep.FullPushed != 0 || rep.FullReason != "" || len(client.pushed) != 0 {
		t.Fatalf("con cursor y sin pendientes no debe publicar nada: %+v pushed=%v", rep, client.pushed)
	}
}

func TestSyncHubResetRepone(t *testing.T) {
	ctx := context.Background()
	obs := newFakeObs()
	obs.Add(ctx, domain.Memory{SyncID: "mem-a", Type: domain.TypeDecision, Scope: domain.ScopeProject, Title: "viva", Content: "c", UpdatedAt: time.Unix(1700000000, 0).UTC()})
	q := newQueueSync()
	q.SetCursor(ctx, "remote", 40, "")
	client := &fakeClient{pullCursor: 0} // hub vacío: perdió todo

	rep, err := newSyncService(q, client, obs).Sync(ctx, SyncOptions{Push: true, Pull: true})
	if err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if !rep.Pull.HubReset || rep.FullPushed != 1 || rep.FullReason != "el hub perdió su historial" {
		t.Fatalf("un hub reiniciado debe disparar la reposición: %+v", rep)
	}
}

func TestSyncFullReiniciaCursor(t *testing.T) {
	ctx := context.Background()
	q := newQueueSync()
	q.SetCursor(ctx, "remote", 7, "")
	client := &fakeClient{pullCursor: 7}

	rep, err := newSyncService(q, client, newFakeObs()).Sync(ctx, SyncOptions{Full: true})
	if err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if rep.FullReason != "pedida" {
		t.Errorf("--full debe reportarse como pedida: %+v", rep)
	}
	if client.gotCursor != 0 {
		t.Errorf("--full debe bajar el feed desde 0, pidió desde %d", client.gotCursor)
	}
}

func TestWithSyncHubURLAislaElCursorPorHub(t *testing.T) {
	q := newQueueSync()
	a := NewSyncService(q, &fakeClient{}, newFakeObs(), passthroughUoW{}, "tok", WithSyncHubURL("https://hub.a.com/"))
	a2 := NewSyncService(q, &fakeClient{}, newFakeObs(), passthroughUoW{}, "tok", WithSyncHubURL("https://HUB.a.com"))
	b := NewSyncService(q, &fakeClient{}, newFakeObs(), passthroughUoW{}, "tok", WithSyncHubURL("https://hub.b.com"))
	c := NewSyncService(q, &fakeClient{}, newFakeObs(), passthroughUoW{}, "otro", WithSyncHubURL("https://hub.a.com"))

	if a.cursorKey != a2.cursorKey {
		t.Errorf("la misma URL (con barra final o mayúsculas) debe dar la misma clave: %q vs %q", a.cursorKey, a2.cursorKey)
	}
	if a.cursorKey == b.cursorKey || a.cursorKey == c.cursorKey {
		t.Errorf("otro hub u otro token deben tener cursor propio: a=%q b=%q c=%q", a.cursorKey, b.cursorKey, c.cursorKey)
	}
	if a.cursorKey == "remote" || a.queueTarget != "remote" {
		t.Errorf("el cursor se separa de la cola, la cola sigue en 'remote': cursor=%q cola=%q", a.cursorKey, a.queueTarget)
	}
}

func TestStatusInformaPendientesYHub(t *testing.T) {
	ctx := context.Background()
	q := newQueueSync(memMutation(1, "mem-a"), memMutation(2, "mem-b"),
		domain.SyncMutation{Seq: 3, TargetKey: "remote", Entity: domain.SyncEntityPrompt, EntityKey: "p"})
	q.SetCursor(ctx, "remote", 12, "")
	client := &fakeClient{pingErr: errors.New("sin conexión")}

	st, err := newSyncService(q, client, newFakeObs()).Status(ctx)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if st.PendingMemories != 2 || st.PendingOther != 1 || st.Cursor != 12 {
		t.Errorf("estado inesperado: %+v", st)
	}
	if st.HubErr == nil {
		t.Error("un hub que no responde debe informarse en HubErr")
	}
}

// scriptedClient responde cada Pull y cada Push con lo que la prueba programó, en orden.
type scriptedClient struct {
	fakeClient
	pulls   []ports.PullResponse
	pushIDs []string
}

func (c *scriptedClient) Pull(context.Context, string, string, int64, string) (ports.PullResponse, error) {
	res := c.pulls[0]
	if len(c.pulls) > 1 {
		c.pulls = c.pulls[1:]
	}
	return res, nil
}

func (c *scriptedClient) Push(context.Context, string, string, []ports.Change) (string, error) {
	id := c.pushIDs[0]
	c.pushIDs = c.pushIDs[1:]
	return id, nil
}

func TestFullPushSoloAnotaElHubSiTodosLosLotesCoinciden(t *testing.T) {
	ctx := context.Background()
	obs := newFakeObs()
	for i := range fullPushPage + 1 { // dos lotes
		obs.Add(ctx, domain.Memory{SyncID: fmt.Sprintf("mem-%04d", i), Type: domain.TypeDecision, Scope: domain.ScopeProject, Title: "t", Content: "c", UpdatedAt: time.Unix(1700000000, 0).UTC()})
	}
	for name, tc := range map[string]struct {
		ids  []string
		want string
	}{
		"mismo hub":         {[]string{"h1", "h1"}, "h1"},
		"cambia de hub":     {[]string{"h1", "h2"}, ""},
		"primero sin ident": {[]string{"", "h1"}, ""},
		"último sin ident":  {[]string{"h1", ""}, ""},
	} {
		q := newQueueSync()
		if _, err := newSyncService(q, &scriptedClient{pushIDs: tc.ids}, obs).FullPush(ctx, "h1"); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := q.cursors["remote"].PublishedHubID; got != tc.want {
			t.Errorf("%s: publicado %q, se esperaba %q", name, got, tc.want)
		}
	}
}

// TestSyncSumaLasDosBajadas: lo que informa la segunda no debe tapar lo de la primera.
func TestSyncSumaLasDosBajadas(t *testing.T) {
	ctx := context.Background()
	remote := func(id string) ports.Change {
		return changeFor(domain.Memory{SyncID: id, Type: domain.TypeDiscovery, Scope: domain.ScopeProject, Title: id, Content: "c", UpdatedAt: time.Unix(1700000000, 0).UTC()})
	}
	client := &scriptedClient{
		pushIDs: []string{"h1"},
		pulls: []ports.PullResponse{
			{Changes: []ports.Change{remote("mem-a")}, Cursor: 1, HubID: "h1"},
			{Changes: []ports.Change{remote("mem-b")}, Cursor: 2, HubID: "h1"},
		},
	}

	rep, err := newSyncService(newQueueSync(), client, newFakeObs()).Sync(ctx, SyncOptions{Push: true, Pull: true})
	if err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if rep.Pull.Applied != 2 || rep.Pull.NewCursor != 2 {
		t.Errorf("se esperaban 2 aplicadas y cursor 2: %+v", rep.Pull)
	}
}

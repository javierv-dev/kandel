package sqlite

import (
	"context"
	"testing"

	"github.com/javierv-dev/kandel/internal/domain"
)

// addMem inserta una memoria con el sync_id dado (sin sesión) y devuelve su id.
func addMem(t *testing.T, repo *MemoryRepo, syncID, title string) int64 {
	t.Helper()
	m := sampleMemory()
	m.SessionID = ""
	m.SyncID = syncID
	m.Title = title
	m.NormalizedHash = "h-" + syncID + "-" + title
	id, err := repo.Add(context.Background(), m)
	if err != nil {
		t.Fatalf("Add %s: %v", syncID, err)
	}
	return id
}

func TestGetBySyncIDAnyIncluyeBorradas(t *testing.T) {
	db := newTestDB(t)
	repo := NewMemoryRepo(db)
	ctx := context.Background()

	id := addMem(t, repo, "mem-a", "a")
	if err := repo.SoftDelete(ctx, id, baseTime); err != nil {
		t.Fatalf("SoftDelete: %v", err)
	}
	if m, _ := repo.GetBySyncID(ctx, "mem-a"); m != nil {
		t.Fatal("GetBySyncID no debe ver borradas")
	}
	m, err := repo.GetBySyncIDAny(ctx, "mem-a")
	if err != nil || m == nil || !m.IsDeleted() {
		t.Fatalf("GetBySyncIDAny debe devolver la borrada con DeletedAt: %+v err %v", m, err)
	}

	// Con una fila viva del mismo sync_id, gana la viva.
	addMem(t, repo, "mem-a", "a viva")
	m, _ = repo.GetBySyncIDAny(ctx, "mem-a")
	if m == nil || m.IsDeleted() || m.Title != "a viva" {
		t.Fatalf("debe preferir la fila viva: %+v", m)
	}
}

func TestListForSyncUnaPorSyncIDYPagina(t *testing.T) {
	db := newTestDB(t)
	repo := NewMemoryRepo(db)
	ctx := context.Background()

	addMem(t, repo, "mem-a", "a")
	idB := addMem(t, repo, "mem-b", "b")
	addMem(t, repo, "mem-c", "c vieja")
	addMem(t, repo, "mem-c", "c viva")
	if err := repo.SoftDelete(ctx, idB, baseTime); err != nil {
		t.Fatalf("SoftDelete: %v", err)
	}

	page1, err := repo.ListForSync(ctx, "", 2)
	if err != nil {
		t.Fatalf("ListForSync: %v", err)
	}
	if len(page1) != 2 || page1[0].SyncID != "mem-a" || page1[1].SyncID != "mem-b" || !page1[1].IsDeleted() {
		t.Fatalf("página 1 inesperada: %+v", page1)
	}
	page2, err := repo.ListForSync(ctx, page1[1].SyncID, 2)
	if err != nil {
		t.Fatalf("ListForSync p2: %v", err)
	}
	if len(page2) != 1 || page2[0].SyncID != "mem-c" || page2[0].IsDeleted() {
		t.Fatalf("página 2 debe traer una sola fila viva de mem-c: %+v", page2)
	}
}

func TestCountPendingPorEntidad(t *testing.T) {
	db := newTestDB(t)
	repo := NewSyncRepo(db)
	ctx := context.Background()
	for _, e := range []domain.SyncEntity{domain.SyncEntityMemory, domain.SyncEntityMemory, domain.SyncEntityPrompt} {
		if err := repo.EnqueueMutation(ctx, domain.SyncMutation{TargetKey: "remote", Entity: e, EntityKey: "k", Op: domain.SyncOpUpsert, Payload: []byte("{}")}); err != nil {
			t.Fatalf("EnqueueMutation: %v", err)
		}
	}
	pending, _ := repo.ListPending(ctx, "remote", 0, 10)
	if err := repo.Ack(ctx, "remote", []int64{pending[0].Seq}); err != nil {
		t.Fatalf("Ack: %v", err)
	}
	counts, err := repo.CountPending(ctx, "remote")
	if err != nil {
		t.Fatalf("CountPending: %v", err)
	}
	if counts[domain.SyncEntityMemory] != 1 || counts[domain.SyncEntityPrompt] != 1 {
		t.Fatalf("conteo inesperado: %v", counts)
	}
}

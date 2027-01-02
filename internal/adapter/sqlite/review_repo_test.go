package sqlite

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/javierv-dev/kandel/internal/domain"
	"github.com/javierv-dev/kandel/internal/service"
)

// Las pruebas del servicio van aquí porque la reserva y la selección dependen del SQL real.

type fakeInspector struct{ snap domain.RepoSnapshot }

func (f *fakeInspector) Snapshot(context.Context, string) (domain.RepoSnapshot, error) {
	return f.snap, nil
}

type movingClock struct{ now time.Time }

func (c *movingClock) Now() time.Time { return c.now }

type reviewFixture struct {
	*testing.T
	svc   *service.ReviewService
	repo  *fakeInspector
	clock *movingClock
	mems  *MemoryRepo
	usage *UsageRepo
}

func newReviewFixture(t *testing.T, max int) reviewFixture {
	t.Helper()
	db := newTestDB(t)
	f := reviewFixture{T: t, mems: NewMemoryRepo(db), usage: NewUsageRepo(db), clock: &movingClock{now: baseTime},
		repo: &fakeInspector{snap: domain.RepoSnapshot{Root: "/repo", CurrentBranch: "main", Deleted: map[string]bool{"a/viejo.md": true, "a/otro.md": true}}}}
	f.svc = service.NewReviewService(f.mems, f.usage, NewReviewRepo(db), f.repo, NewUnitOfWork(db), f.clock, max, 24*time.Hour)
	return f
}

func (f reviewFixture) add(title, content string, mutate ...func(*domain.Memory)) int64 {
	f.Helper()
	m := sampleMemory()
	m.SessionID, m.Project, m.Scope, m.Type = "", "demo", domain.ScopeProject, domain.TypeDecision
	m.SyncID, m.NormalizedHash, m.Title, m.Content = "sync-"+title, "hash-"+title, title, content
	for _, fn := range mutate {
		fn(&m)
	}
	id, err := f.mems.Add(context.Background(), m)
	if err != nil {
		f.Fatal(err)
	}
	return id
}

func (f reviewFixture) start(force bool) []int64 {
	f.Helper()
	batch, err := f.svc.Start(context.Background(), "demo", "/repo", force)
	if err != nil {
		f.Fatalf("Start: %v", err)
	}
	var ids []int64
	for _, c := range batch.Candidates {
		ids = append(ids, c.Memory.ID)
	}
	return ids
}

func (f reviewFixture) record(results ...service.ReviewResult) {
	f.Helper()
	if err := f.svc.Record(context.Background(), "demo", "/repo", results); err != nil {
		f.Fatalf("Record: %v", err)
	}
}

func (f reviewFixture) status() service.ReviewStatus {
	f.Helper()
	if err := f.svc.Refresh(context.Background(), "demo", "/repo"); err != nil {
		f.Fatalf("Refresh: %v", err)
	}
	st, err := f.svc.Status(context.Background(), "demo")
	if err != nil {
		f.Fatalf("Status: %v", err)
	}
	return st
}

func ok(id int64) service.ReviewResult {
	return service.ReviewResult{ID: id, Verdict: domain.VerdictCurrent}
}

func TestReviewSelectsSuspectsFirstThenFills(t *testing.T) {
	f := newReviewFixture(t, 3)
	plain := f.add("sin indicios", "regla")
	f.add("otra sin indicios", "regla")
	rare := f.add("poco usada", "ver a/viejo.md")
	hot := f.add("muy usada", "ver a/otro.md")
	f.add("global", "ver a/viejo.md", func(m *domain.Memory) { m.Scope = domain.ScopeGlobal })
	f.add("bitácora", "ver a/viejo.md", func(m *domain.Memory) { m.Type = domain.TypeJournal })
	f.add("otro proyecto", "ver a/viejo.md", func(m *domain.Memory) { m.Project = "ajeno" })
	if err := f.usage.RecordInjected(context.Background(), []int64{hot}, baseTime); err != nil {
		t.Fatal(err)
	}
	if got, want := fmt.Sprint(f.start(false)), fmt.Sprint([]int64{hot, rare, plain}); got != want {
		t.Errorf("selección = %v, se esperaba %v", got, want)
	}
}

func TestReviewFillAloneIsNotDue(t *testing.T) {
	f := newReviewFixture(t, 10)
	f.add("sin indicios", "regla")
	if st := f.status(); st.Due || st.Suspects != 0 {
		t.Errorf("sin sospechosas no debe avisar: %+v", st)
	}
}

func TestReviewedMemoryReturnsOnlyIfSomethingChanges(t *testing.T) {
	f := newReviewFixture(t, 10)
	id := f.add("cita", "ver a/viejo.md y b/nuevo.md")
	if st := f.status(); !st.Due || st.Suspects != 1 {
		t.Fatalf("debe haber una sospechosa: %+v", st)
	}
	f.start(false)
	f.record(ok(id))
	f.clock.now = f.clock.now.Add(48 * time.Hour)
	if st := f.status(); st.Suspects != 0 || st.Awaiting != 0 {
		t.Errorf("revisada y vigente no debe volver: %+v", st)
	}
	f.repo.snap.Deleted["b/nuevo.md"] = true // un indicio nuevo
	if st := f.status(); st.Suspects != 1 {
		t.Errorf("con un indicio nuevo debe volver: %+v", st)
	}
}

func TestReviewAwaitingUntilResolved(t *testing.T) {
	f := newReviewFixture(t, 10)
	ctx := context.Background()
	id := f.add("cita", "ver a/viejo.md")
	f.start(false)
	f.record(service.ReviewResult{ID: id, Verdict: domain.VerdictFix, ProposedText: "nuevo"})
	if st := f.status(); st.Awaiting != 1 || st.Suspects != 0 {
		t.Fatalf("la propuesta debe esperar al usuario: %+v", st)
	}
	// El usuario aprueba un texto que aún cita el archivo borrado, a propósito.
	m, _ := f.mems.Get(ctx, id)
	m.Content = "a/viejo.md se borró"
	if _, err := f.mems.Update(ctx, id, *m); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.Resolve(ctx, []int64{id}); err != nil {
		t.Fatal(err)
	}
	if st := f.status(); st.Awaiting != 0 || st.Suspects != 0 {
		t.Errorf("decidida no debe volver: %+v", st)
	}
}

func TestReviewLimits(t *testing.T) {
	f := newReviewFixture(t, 10)
	ctx := context.Background()
	id := f.add("cita", "ver a/viejo.md")
	start := func(force bool) error {
		_, err := f.svc.Start(ctx, "demo", "/repo", force)
		return err
	}
	f.start(false)
	if err := start(true); !errors.Is(err, service.ErrReviewUnavailable) {
		t.Errorf("ni a pedido debe interrumpir otra en curso: %v", err)
	}
	f.clock.now = f.clock.now.Add(31 * time.Minute)
	if err := start(false); err != nil {
		t.Errorf("una abandonada debe liberarse: %v", err)
	}
	f.record(ok(id))
	f.clock.now = f.clock.now.Add(time.Hour)
	if err := start(false); !errors.Is(err, service.ErrReviewUnavailable) {
		t.Errorf("no debe repetirse el mismo día: %v", err)
	}
	if err := start(true); err != nil {
		t.Errorf("a pedido del usuario no espera: %v", err)
	}
	f.record(ok(id))
	f.clock.now = f.clock.now.Add(24 * time.Hour)
	if err := start(false); err != nil {
		t.Errorf("al día siguiente debe permitirse: %v", err)
	}
}

func TestReviewConcurrentStartsReserveOnce(t *testing.T) {
	f := newReviewFixture(t, 10)
	f.add("cita", "ver a/viejo.md")
	var wg sync.WaitGroup
	results := make(chan error, 8)
	for range cap(results) {
		wg.Go(func() {
			_, err := f.svc.Start(context.Background(), "demo", "/repo", false)
			results <- err
		})
	}
	wg.Wait()
	close(results)
	won := 0
	for err := range results {
		if err == nil {
			won++
		} else if !errors.Is(err, service.ErrReviewUnavailable) {
			t.Errorf("error inesperado: %v", err)
		}
	}
	if won != 1 {
		t.Errorf("%d sesiones tomaron la revisión, se esperaba 1", won)
	}
}

func TestReviewRecordIsAllOrNothing(t *testing.T) {
	f := newReviewFixture(t, 10)
	good, bad := f.add("una", "ver a/viejo.md"), f.add("dos", "ver a/otro.md")
	f.start(false)
	for name, r := range map[string]service.ReviewResult{
		"veredicto desconocido":  {ID: bad, Verdict: "quizás"},
		"corregir sin texto":     {ID: bad, Verdict: domain.VerdictFix},
		"caducada sin evidencia": {ID: bad, Verdict: domain.VerdictExpired},
		"memoria inexistente":    {ID: 9999, Verdict: domain.VerdictCurrent},
	} {
		if err := f.svc.Record(context.Background(), "demo", "/repo", []service.ReviewResult{ok(good), r}); err == nil {
			t.Errorf("%s: debe rechazarse", name)
		}
	}
	if st := f.status(); st.Suspects != 2 {
		t.Errorf("un envío inválido no debe guardar nada: %+v", st)
	}
}

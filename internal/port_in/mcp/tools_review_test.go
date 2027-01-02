package mcp

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/javierv-dev/kandel/internal/domain"
	"github.com/javierv-dev/kandel/internal/service"
)

type fakeReview struct {
	batch    service.ReviewBatch
	force    bool
	recorded []service.ReviewResult
	resolved []int64
}

func (f *fakeReview) Start(_ context.Context, _, _ string, force bool) (service.ReviewBatch, error) {
	f.force = force
	return f.batch, nil
}
func (f *fakeReview) Record(_ context.Context, _, _ string, r []service.ReviewResult) error {
	f.recorded = r
	return nil
}
func (f *fakeReview) Awaiting(context.Context, string) ([]service.AwaitingReview, error) {
	return nil, nil
}
func (f *fakeReview) Resolve(_ context.Context, ids []int64) error { f.resolved = ids; return nil }

func TestHandleReview(t *testing.T) {
	dir, err := filepath.Abs(".")
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeReview{batch: service.ReviewBatch{Candidates: []service.ReviewCandidate{{Memory: domain.Memory{ID: 7}}}}}
	call := func(args map[string]any) bool {
		t.Helper()
		res, err := handleReview(Services{Review: f})(context.Background(), callWith(args))
		if err != nil {
			t.Fatal(err)
		}
		return !res.IsError
	}
	if call(map[string]any{"action": "start", "project": "demo", "dir": "relativa"}) {
		t.Error("una ruta relativa debe rechazarse")
	}
	if call(map[string]any{"action": "start", "dir": dir}) {
		t.Error("sin proyecto debe rechazarse")
	}
	if !call(map[string]any{"action": "start", "project": "demo", "dir": dir, "force": true}) || !f.force {
		t.Error("start debe pasar force")
	}
	if !call(map[string]any{"action": "record", "project": "demo", "dir": dir, "results": []any{
		map[string]any{"id": float64(7), "veredicto": "corregir", "evidencia": "a.md:1", "motivo": "m", "texto_propuesto": "nuevo"},
	}}) {
		t.Error("record válido rechazado")
	}
	want := service.ReviewResult{ID: 7, Verdict: domain.VerdictFix, Evidence: "a.md:1", Reason: "m", ProposedText: "nuevo"}
	if len(f.recorded) != 1 || f.recorded[0] != want {
		t.Errorf("registrado = %+v, se esperaba %+v", f.recorded, want)
	}
	if !call(map[string]any{"action": "resolve", "ids": []any{float64(7)}}) || len(f.resolved) != 1 || f.resolved[0] != 7 {
		t.Errorf("resolve recibió %v", f.resolved)
	}
}

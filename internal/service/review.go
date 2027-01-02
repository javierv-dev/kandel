package service

import (
	"context"
	"sort"

	"github.com/javierv-dev/kandel/internal/domain"
	"github.com/javierv-dev/kandel/internal/ports"
)

// ReviewCandidate es una normativa con indicios de estar desactualizada.
type ReviewCandidate struct {
	Memory   domain.Memory
	Signals  []domain.ReviewSignal
	Injected int // veces servida desde su última edición; cuanto más alta, más daño si es falsa
}

// ReviewService busca memorias que el repositorio pudo haber dejado atrás. Complementa al juez de
// conflictos, que solo compara memorias entre sí.
type ReviewService struct {
	memories  ports.MemoryRepo
	usage     ports.UsageRepo
	inspector ports.RepoInspector
}

// NewReviewService construye el servicio con sus dependencias inyectadas.
func NewReviewService(memories ports.MemoryRepo, usage ports.UsageRepo, inspector ports.RepoInspector) *ReviewService {
	return &ReviewService{memories: memories, usage: usage, inspector: inspector}
}

// Scan devuelve las normativas vivas del proyecto con indicios, de la más a la menos servida, y cuántas
// revisó. No usa IA ni modifica nada. Omite las globales: no tienen un repositorio contra el cual
// comprobarlas.
func (s *ReviewService) Scan(ctx context.Context, project, dir string) ([]ReviewCandidate, int, error) {
	repo, err := s.inspector.Snapshot(ctx, dir)
	if err != nil {
		return nil, 0, err
	}
	memories, err := s.memories.Recent(ctx, ports.RecentQuery{
		Project:           normalizeProject(project),
		Scope:             domain.ScopeProject,
		Types:             []domain.MemoryType{domain.TypeDecision, domain.TypePreference},
		ExcludeSuperseded: true,
		ExcludeResolved:   true,
		Limit:             -1,
	})
	if err != nil {
		return nil, 0, err
	}
	var out []ReviewCandidate
	for _, m := range memories {
		signals := reviewSignals(m, repo)
		if len(signals) == 0 {
			continue
		}
		u, err := s.usage.Get(ctx, m.ID)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, ReviewCandidate{Memory: m, Signals: signals, Injected: u.InjectedSince()})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Injected != out[j].Injected {
			return out[i].Injected > out[j].Injected
		}
		return out[i].Memory.ID < out[j].Memory.ID
	})
	return out, len(memories), nil
}

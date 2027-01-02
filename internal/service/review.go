package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/javierv-dev/kandel/internal/domain"
	"github.com/javierv-dev/kandel/internal/ports"
)

const (
	defaultReviewMax      = 10
	defaultReviewInterval = 24 * time.Hour
	// reviewAbandoned libera una revisión que se empezó y nunca se registró (sesión cerrada).
	reviewAbandoned = 30 * time.Minute
)

// ErrReviewUnavailable: otra sesión está revisando el proyecto, o ya se revisó hace poco.
var ErrReviewUnavailable = errors.New("ya hay una revisión en curso o se hizo una hace poco")

// ReviewCandidate es una normativa propuesta para revisar. Sin indicios, es una de relleno.
type ReviewCandidate struct {
	Memory   domain.Memory
	Signals  []domain.ReviewSignal
	Injected int // veces servida desde su última edición; cuanto más alta, más daño si es falsa
}

// ReviewBatch es lo que recibe quien revisa.
type ReviewBatch struct {
	Root       string
	Branch     string
	Candidates []ReviewCandidate
}

// ReviewResult es el veredicto sobre una memoria.
type ReviewResult struct {
	ID           int64                `json:"id"`
	Verdict      domain.ReviewVerdict `json:"veredicto"`
	Evidence     string               `json:"evidencia"`
	Reason       string               `json:"motivo"`
	ProposedText string               `json:"texto_propuesto"`
}

// ReviewStatus resume el proyecto para el aviso de inicio de sesión.
type ReviewStatus struct {
	Suspects int  `json:"suspects"` // sospechosas sin revisar
	Awaiting int  `json:"awaiting"` // propuestas que esperan al usuario
	Due      bool `json:"due"`      // hay sospechosas y los límites permiten revisar ahora
}

// AwaitingReview es una propuesta que espera la decisión del usuario.
type AwaitingReview struct {
	Memory domain.Memory
	Review domain.MemoryReview
}

// ReviewService busca memorias que el repositorio pudo haber dejado atrás y guarda lo que se concluyó
// de cada una. Complementa al juez de conflictos, que solo compara memorias entre sí. Nunca modifica
// una memoria: eso lo aprueba el usuario.
type ReviewService struct {
	memories  ports.MemoryRepo
	usage     ports.UsageRepo
	reviews   ports.ReviewRepo
	inspector ports.RepoInspector
	uow       ports.UnitOfWork
	clock     ports.Clock
	max       int
	interval  time.Duration
}

// NewReviewService construye el servicio. max (memorias por revisión) e interval (espera entre
// revisiones) no positivos usan el valor por defecto.
func NewReviewService(memories ports.MemoryRepo, usage ports.UsageRepo, reviews ports.ReviewRepo, inspector ports.RepoInspector, uow ports.UnitOfWork, clock ports.Clock, max int, interval time.Duration) *ReviewService {
	if max <= 0 {
		max = defaultReviewMax
	}
	if interval <= 0 {
		interval = defaultReviewInterval
	}
	return &ReviewService{memories: memories, usage: usage, reviews: reviews, inspector: inspector, uow: uow, clock: clock, max: max, interval: interval}
}

// Scan devuelve las normativas vivas del proyecto con indicios, de la más a la menos servida, y cuántas
// miró. No usa IA ni modifica nada.
func (s *ReviewService) Scan(ctx context.Context, project, dir string) ([]ReviewCandidate, int, error) {
	repo, err := s.inspector.Snapshot(ctx, dir)
	if err != nil {
		return nil, 0, err
	}
	memories, err := s.normatives(ctx, project)
	if err != nil {
		return nil, 0, err
	}
	candidates, err := s.candidates(ctx, memories, repo)
	return candidates, len(memories), err
}

// Refresh busca y anota cuántas sospechosas faltan revisar, para el próximo inicio de sesión. Consultar
// el historial de Git tarda segundos, así que no debe correr durante el arranque.
func (s *ReviewService) Refresh(ctx context.Context, project, dir string) error {
	candidates, _, err := s.Scan(ctx, project, dir)
	if err != nil {
		return err
	}
	reviews, err := s.reviews.All(ctx)
	if err != nil {
		return err
	}
	return s.reviews.SetSuspects(ctx, normalizeProject(project), len(unreviewed(candidates, reviews)), s.clock.Now())
}

// Status lee lo último anotado, sin consultar Git.
func (s *ReviewService) Status(ctx context.Context, project string) (ReviewStatus, error) {
	run, err := s.reviews.Run(ctx, normalizeProject(project))
	if err != nil {
		return ReviewStatus{}, err
	}
	awaiting, err := s.Awaiting(ctx, project)
	if err != nil {
		return ReviewStatus{}, err
	}
	now := s.clock.Now()
	free := run.StartedAt.IsZero() ||
		(run.FinishedAt.IsZero() && !run.StartedAt.After(now.Add(-reviewAbandoned))) ||
		(!run.FinishedAt.IsZero() && !run.FinishedAt.After(now.Add(-s.interval)))
	return ReviewStatus{Suspects: run.Suspects, Awaiting: len(awaiting), Due: free && run.Suspects > 0}, nil
}

// Start reserva la revisión y devuelve las memorias a comprobar: primero las sospechosas y, si sobra
// lugar, las que llevan más tiempo sin revisar. force omite la espera entre revisiones (la pidió el
// usuario), pero no interrumpe otra en curso.
func (s *ReviewService) Start(ctx context.Context, project, dir string, force bool) (ReviewBatch, error) {
	project = normalizeProject(project)
	repo, err := s.inspector.Snapshot(ctx, dir)
	if err != nil {
		return ReviewBatch{}, err
	}
	memories, err := s.normatives(ctx, project)
	if err != nil {
		return ReviewBatch{}, err
	}
	candidates, err := s.candidates(ctx, memories, repo)
	if err != nil {
		return ReviewBatch{}, err
	}
	reviews, err := s.reviews.All(ctx)
	if err != nil {
		return ReviewBatch{}, err
	}
	batch := ReviewBatch{Root: repo.Root, Branch: repo.CurrentBranch}
	batch.Candidates = s.fill(unreviewed(candidates, reviews), memories, reviews)
	if len(batch.Candidates) == 0 {
		return batch, nil
	}
	now := s.clock.Now()
	finishedBefore := now.Add(-s.interval)
	if force {
		finishedBefore = now
	}
	ok, err := s.reviews.Begin(ctx, project, now, now.Add(-reviewAbandoned), finishedBefore)
	if err != nil {
		return ReviewBatch{}, err
	}
	if !ok {
		return ReviewBatch{}, ErrReviewUnavailable
	}
	return batch, nil
}

// Record guarda los veredictos y cierra la revisión. Es todo o nada: un resultado inválido no guarda
// ninguno, para que quien revisa pueda corregirlo y reenviar.
func (s *ReviewService) Record(ctx context.Context, project, dir string, results []ReviewResult) error {
	if len(results) == 0 {
		return errors.New("no hay veredictos que registrar")
	}
	project = normalizeProject(project)
	repo, err := s.inspector.Snapshot(ctx, dir)
	if err != nil {
		return err
	}
	memories, err := s.normatives(ctx, project)
	if err != nil {
		return err
	}
	byID := make(map[int64]domain.Memory, len(memories))
	for _, m := range memories {
		byID[m.ID] = m
	}
	now := s.clock.Now()
	reviews := make([]domain.MemoryReview, 0, len(results))
	for _, r := range results {
		m, ok := byID[r.ID]
		if !ok {
			return fmt.Errorf("la memoria %d no es una normativa vigente de %q", r.ID, project)
		}
		if err := r.validate(); err != nil {
			return err
		}
		reviews = append(reviews, domain.MemoryReview{
			MemoryID: m.ID, Fingerprint: reviewFingerprint(m), Signals: reviewSignals(m, repo),
			Verdict: r.Verdict, Evidence: r.Evidence, Reason: r.Reason, ProposedText: r.ProposedText,
			Done: r.Verdict == domain.VerdictCurrent, ReviewedAt: now,
		})
	}
	err = s.uow.Do(ctx, func(ctx context.Context) error {
		for _, rev := range reviews {
			if err := s.reviews.Save(ctx, rev); err != nil {
				return err
			}
		}
		return s.reviews.Finish(ctx, project, now)
	})
	if err != nil {
		return err
	}
	return s.Refresh(ctx, project, dir)
}

func (r ReviewResult) validate() error {
	if !r.Verdict.Valid() {
		return fmt.Errorf("memoria %d: veredicto %q desconocido (vigente, corregir, historia, caducada o dudosa)", r.ID, r.Verdict)
	}
	if r.Verdict == domain.VerdictFix && strings.TrimSpace(r.ProposedText) == "" {
		return fmt.Errorf("memoria %d: «corregir» necesita texto_propuesto", r.ID)
	}
	if r.Verdict == domain.VerdictExpired && strings.TrimSpace(r.Evidence) == "" {
		return fmt.Errorf("memoria %d: «caducada» necesita evidencia del repositorio", r.ID)
	}
	return nil
}

// Awaiting lista las propuestas sin decidir. Una memoria que ya se archivó, pasó a bitácora o cambió de
// texto deja de aparecer sola.
func (s *ReviewService) Awaiting(ctx context.Context, project string) ([]AwaitingReview, error) {
	memories, err := s.normatives(ctx, project)
	if err != nil {
		return nil, err
	}
	reviews, err := s.reviews.All(ctx)
	if err != nil {
		return nil, err
	}
	var out []AwaitingReview
	for _, m := range memories {
		if rev, ok := reviews[m.ID]; ok && !rev.Done && rev.Fingerprint == reviewFingerprint(m) {
			out = append(out, AwaitingReview{Memory: m, Review: rev})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Memory.ID < out[j].Memory.ID })
	return out, nil
}

// Resolve marca propuestas como decididas, se hayan aplicado o no. Toma la huella del texto actual para
// que una corrección recién aprobada no vuelva a resultar sospechosa.
func (s *ReviewService) Resolve(ctx context.Context, ids []int64) error {
	if len(ids) == 0 {
		return errors.New("indica qué memorias se decidieron")
	}
	reviews, err := s.reviews.All(ctx)
	if err != nil {
		return err
	}
	return s.uow.Do(ctx, func(ctx context.Context) error {
		for _, id := range ids {
			rev, ok := reviews[id]
			if !ok {
				return fmt.Errorf("la memoria %d no tiene una revisión registrada", id)
			}
			m, err := s.memories.Get(ctx, id)
			if err != nil {
				return err
			}
			if m != nil {
				rev.Fingerprint = reviewFingerprint(*m)
			}
			rev.Done = true
			if err := s.reviews.Save(ctx, rev); err != nil {
				return err
			}
		}
		return nil
	})
}

// normatives devuelve las normativas vivas del proyecto. Omite las globales: no tienen un repositorio
// contra el cual comprobarlas.
func (s *ReviewService) normatives(ctx context.Context, project string) ([]domain.Memory, error) {
	return s.memories.Recent(ctx, ports.RecentQuery{
		Project:           normalizeProject(project),
		Scope:             domain.ScopeProject,
		Types:             []domain.MemoryType{domain.TypeDecision, domain.TypePreference},
		ExcludeSuperseded: true,
		ExcludeResolved:   true,
		Limit:             -1,
	})
}

func (s *ReviewService) candidates(ctx context.Context, memories []domain.Memory, repo domain.RepoSnapshot) ([]ReviewCandidate, error) {
	var out []ReviewCandidate
	for _, m := range memories {
		signals := reviewSignals(m, repo)
		if len(signals) == 0 {
			continue
		}
		u, err := s.usage.Get(ctx, m.ID)
		if err != nil {
			return nil, err
		}
		out = append(out, ReviewCandidate{Memory: m, Signals: signals, Injected: u.InjectedSince()})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Injected != out[j].Injected {
			return out[i].Injected > out[j].Injected
		}
		return out[i].Memory.ID < out[j].Memory.ID
	})
	return out, nil
}

// fill recorta las sospechosas al máximo y completa los lugares libres con las normativas que llevan más
// tiempo sin revisar. Salta las que ya esperan una decisión.
func (s *ReviewService) fill(suspects []ReviewCandidate, memories []domain.Memory, reviews map[int64]domain.MemoryReview) []ReviewCandidate {
	if len(suspects) >= s.max {
		return suspects[:s.max]
	}
	taken := map[int64]bool{}
	for _, c := range suspects {
		taken[c.Memory.ID] = true
	}
	var rest []domain.Memory
	for _, m := range memories {
		if rev, ok := reviews[m.ID]; !taken[m.ID] && (!ok || rev.Done) {
			rest = append(rest, m)
		}
	}
	sort.Slice(rest, func(i, j int) bool {
		a, b := reviews[rest[i].ID].ReviewedAt, reviews[rest[j].ID].ReviewedAt
		if !a.Equal(b) {
			return a.Before(b)
		}
		return rest[i].ID < rest[j].ID
	})
	for _, m := range rest[:min(len(rest), s.max-len(suspects))] {
		suspects = append(suspects, ReviewCandidate{Memory: m})
	}
	return suspects
}

// unreviewed descarta las candidatas ya revisadas con el mismo texto y sin indicios nuevos.
func unreviewed(candidates []ReviewCandidate, reviews map[int64]domain.MemoryReview) []ReviewCandidate {
	var out []ReviewCandidate
	for _, c := range candidates {
		rev, ok := reviews[c.Memory.ID]
		isNew := func(sig domain.ReviewSignal) bool { return !slices.Contains(rev.Signals, sig) }
		if !ok || rev.Fingerprint != reviewFingerprint(c.Memory) || slices.ContainsFunc(c.Signals, isNew) {
			out = append(out, c)
		}
	}
	return out
}

func reviewFingerprint(m domain.Memory) string {
	sum := sha256.Sum256([]byte(m.Title + "\x00" + m.Content))
	return hex.EncodeToString(sum[:])
}

package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/javierv-dev/kandel/internal/domain"
	"github.com/javierv-dev/kandel/internal/ports"
)

// ReviewRepo implementa ports.ReviewRepo sobre SQLite. Es local, igual que UsageRepo.
type ReviewRepo struct {
	db execer
}

var _ ports.ReviewRepo = (*ReviewRepo)(nil)

// NewReviewRepo crea el repositorio sobre la conexión dada.
func NewReviewRepo(db *DB) *ReviewRepo { return &ReviewRepo{db: db.sql} }

// All devuelve la última revisión de cada memoria, por id.
func (r *ReviewRepo) All(ctx context.Context) (map[int64]domain.MemoryReview, error) {
	rows, err := execFromCtx(ctx, r.db).QueryContext(ctx, `
		SELECT memory_id, fingerprint, signals, verdict, evidence, reason, proposed_text, done, reviewed_at
		FROM memory_reviews`)
	if err != nil {
		return nil, fmt.Errorf("sqlite: listar revisiones: %w", err)
	}
	defer rows.Close()
	out := map[int64]domain.MemoryReview{}
	for rows.Next() {
		var (
			rev         domain.MemoryReview
			signals, at string
		)
		if err := rows.Scan(&rev.MemoryID, &rev.Fingerprint, &signals, &rev.Verdict, &rev.Evidence, &rev.Reason,
			&rev.ProposedText, &rev.Done, &at); err != nil {
			return nil, fmt.Errorf("sqlite: leer revisión: %w", err)
		}
		if err := json.Unmarshal([]byte(signals), &rev.Signals); err != nil {
			return nil, fmt.Errorf("sqlite: indicios de la memoria %d: %w", rev.MemoryID, err)
		}
		if rev.ReviewedAt, err = parseTime(at); err != nil {
			return nil, fmt.Errorf("sqlite: fecha de revisión de la memoria %d: %w", rev.MemoryID, err)
		}
		out[rev.MemoryID] = rev
	}
	return out, rows.Err()
}

// Save guarda la revisión de una memoria y reemplaza la anterior.
func (r *ReviewRepo) Save(ctx context.Context, rev domain.MemoryReview) error {
	signals, err := json.Marshal(rev.Signals)
	if err != nil {
		return fmt.Errorf("sqlite: serializar indicios: %w", err)
	}
	_, err = execFromCtx(ctx, r.db).ExecContext(ctx, `
		INSERT OR REPLACE INTO memory_reviews
			(memory_id, fingerprint, signals, verdict, evidence, reason, proposed_text, done, reviewed_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		rev.MemoryID, rev.Fingerprint, string(signals), rev.Verdict, rev.Evidence, rev.Reason, rev.ProposedText,
		rev.Done, formatTime(rev.ReviewedAt))
	if err != nil {
		return fmt.Errorf("sqlite: guardar la revisión de la memoria %d: %w", rev.MemoryID, err)
	}
	return nil
}

// Run devuelve el estado del proyecto; el cero si nunca se buscó ni se revisó.
func (r *ReviewRepo) Run(ctx context.Context, project string) (domain.ReviewRun, error) {
	var (
		run                        domain.ReviewRun
		scanned, started, finished string
	)
	err := execFromCtx(ctx, r.db).QueryRowContext(ctx, `
		SELECT suspects, ifnull(scanned_at, ''), ifnull(started_at, ''), ifnull(finished_at, '')
		FROM review_runs WHERE project = ?`, project).Scan(&run.Suspects, &scanned, &started, &finished)
	if errors.Is(err, sql.ErrNoRows) {
		return run, nil
	}
	if err != nil {
		return run, fmt.Errorf("sqlite: leer el estado de revisión: %w", err)
	}
	var errs [3]error
	run.ScannedAt, errs[0] = parseTime(scanned)
	run.StartedAt, errs[1] = parseTime(started)
	run.FinishedAt, errs[2] = parseTime(finished)
	return run, errors.Join(errs[:]...)
}

// SetSuspects anota el resultado de una búsqueda.
func (r *ReviewRepo) SetSuspects(ctx context.Context, project string, n int, at time.Time) error {
	_, err := execFromCtx(ctx, r.db).ExecContext(ctx, `
		INSERT INTO review_runs (project, suspects, scanned_at) VALUES (?, ?, ?)
		ON CONFLICT(project) DO UPDATE SET suspects = excluded.suspects, scanned_at = excluded.scanned_at`,
		project, n, formatTime(at))
	if err != nil {
		return fmt.Errorf("sqlite: anotar sospechosas: %w", err)
	}
	return nil
}

// Begin reserva la revisión del proyecto en una sola sentencia, para que dos sesiones no la tomen a la
// vez. Devuelve false si hay otra en curso o la última terminó después de finishedBefore.
func (r *ReviewRepo) Begin(ctx context.Context, project string, now, abandonedBefore, finishedBefore time.Time) (bool, error) {
	res, err := execFromCtx(ctx, r.db).ExecContext(ctx, `
		INSERT INTO review_runs (project, started_at) VALUES (?, ?)
		ON CONFLICT(project) DO UPDATE SET started_at = excluded.started_at, finished_at = NULL
		WHERE started_at IS NULL
		   OR (finished_at IS NULL AND started_at <= ?)
		   OR finished_at <= ?`,
		project, formatTime(now), formatTime(abandonedBefore), formatTime(finishedBefore))
	if err != nil {
		return false, fmt.Errorf("sqlite: reservar la revisión: %w", err)
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// Finish cierra la revisión en curso; si no hay ninguna, no hace nada.
func (r *ReviewRepo) Finish(ctx context.Context, project string, at time.Time) error {
	_, err := execFromCtx(ctx, r.db).ExecContext(ctx, `
		UPDATE review_runs SET finished_at = ? WHERE project = ? AND started_at IS NOT NULL AND finished_at IS NULL`,
		formatTime(at), project)
	if err != nil {
		return fmt.Errorf("sqlite: cerrar la revisión: %w", err)
	}
	return nil
}

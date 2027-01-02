package service

import (
	"reflect"
	"testing"

	"github.com/javierv-dev/kandel/internal/domain"
)

func TestReviewSignals(t *testing.T) {
	repo := domain.RepoSnapshot{
		Files: map[string]bool{
			"fases/paneles/scripts/validar.py": true,
			"docs/guia.md":                     true,
			"feat/demo/a.go":                   true,
		},
		Deleted: map[string]bool{
			"guias/09_miniatura.md": true,
			"scripts/validar.py":    true, // movido a fases/paneles/
			"docs/guia.md":          true, // borrado y vuelto a crear
			"fuera/x.md":            true,
		},
		Branches: map[string]bool{"feat/viva": true},
	}
	sig := func(k domain.ReviewSignalKind, d string) domain.ReviewSignal {
		return domain.ReviewSignal{Kind: k, Detail: d}
	}
	tests := []struct {
		name, text string
		want       []domain.ReviewSignal
	}{
		{"archivo borrado", "ver `guias/09_miniatura.md`.", []domain.ReviewSignal{sig(domain.SignalPath, "guias/09_miniatura.md")}},
		{"barra invertida y repetido", `guias\09_miniatura.md y guias/09_miniatura.md`, []domain.ReviewSignal{sig(domain.SignalPath, "guias/09_miniatura.md")}},
		{"archivo movido", "en `scripts/validar.py`", nil},
		{"archivo recreado", "en docs/guia.md", nil},
		{"nunca estuvo en el repo", "en otro/repo.md", nil},
		{"comodín", "runs/<slug>/fuera/x.md", nil},
		{"carpeta del usuario", "~/fuera/x.md", nil},
		{"absoluta", "C:/fuera/x.md y /fuera/x.md", nil},
		{"url", "https://ejemplo.com/fuera/x.md", nil},
		{"rama borrada", "en la rama feat/vieja.", []domain.ReviewSignal{sig(domain.SignalBranch, "feat/vieja")}},
		{"rama viva", "en la rama feat/viva", nil},
		{"carpeta que parece rama", "mira feat/demo", nil},
		{"trabajo a medias", "Implementado, sin commitear aún", []domain.ReviewSignal{sig(domain.SignalState, "sin commitear")}},
		{"pendiente concreto", "pendiente de integrar", []domain.ReviewSignal{sig(domain.SignalState, "pendiente de integrar")}},
		{"pendiente suelto", "lista los recibos pendientes y el pago pendiente", nil},
		{"instrucción", "un commit por tarea, sin push", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := reviewSignals(domain.Memory{Title: "t", Content: tt.text}, repo)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("señales = %v, se esperaba %v", got, tt.want)
			}
		})
	}
}

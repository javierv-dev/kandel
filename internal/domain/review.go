package domain

import "time"

// ReviewSignalKind clasifica un indicio, hallado sin IA, de que una memoria quedó desactualizada.
type ReviewSignalKind string

const (
	// SignalPath: cita un archivo que existió en el repositorio y ya no está.
	SignalPath ReviewSignalKind = "ruta"
	// SignalState: describe trabajo sin terminar ("sin commit", "pendiente de integrar").
	SignalState ReviewSignalKind = "estado"
	// SignalBranch: cita una rama de Git que ya no existe.
	SignalBranch ReviewSignalKind = "rama"
)

// ReviewSignal es un indicio concreto; Detail es el texto de la memoria que lo provocó.
type ReviewSignal struct {
	Kind   ReviewSignalKind `json:"kind"`
	Detail string           `json:"detail"`
}

// ReviewVerdict es lo que concluye quien compara una memoria con el repositorio.
type ReviewVerdict string

const (
	// VerdictCurrent: el repositorio la confirma o no la contradice.
	VerdictCurrent ReviewVerdict = "vigente"
	// VerdictFix: sigue valiendo, pero con datos viejos.
	VerdictFix ReviewVerdict = "corregir"
	// VerdictHistory: cuenta un avance, no una regla.
	VerdictHistory ReviewVerdict = "historia"
	// VerdictExpired: el repositorio la contradice.
	VerdictExpired ReviewVerdict = "caducada"
	// VerdictUnsure: el repositorio no basta para saberlo.
	VerdictUnsure ReviewVerdict = "dudosa"
)

// Valid indica si el veredicto es uno de los reconocidos.
func (v ReviewVerdict) Valid() bool {
	switch v {
	case VerdictCurrent, VerdictFix, VerdictHistory, VerdictExpired, VerdictUnsure:
		return true
	default:
		return false
	}
}

// MemoryReview es la última revisión de una memoria. Es local: cada máquina ve su propia copia del
// repositorio.
type MemoryReview struct {
	MemoryID     int64
	Fingerprint  string         // huella del texto revisado
	Signals      []ReviewSignal // indicios que ya se tuvieron en cuenta
	Verdict      ReviewVerdict
	Evidence     string
	Reason       string
	ProposedText string
	Done         bool // false = espera una decisión del usuario
	ReviewedAt   time.Time
}

// ReviewRun es el estado de la revisión de un proyecto. Un tiempo cero significa "nunca".
type ReviewRun struct {
	Suspects   int // sospechosas sin revisar en la última búsqueda
	ScannedAt  time.Time
	StartedAt  time.Time
	FinishedAt time.Time // cero con StartedAt puesto = en curso o abandonada
}

// RepoSnapshot es lo que la revisión necesita saber de un repositorio Git. Rutas relativas a la raíz,
// con "/".
type RepoSnapshot struct {
	Root          string
	CurrentBranch string // vacío con HEAD suelto
	Files         map[string]bool
	Deleted       map[string]bool // rutas borradas o movidas en algún commit
	Branches      map[string]bool // locales y remotas, sin el prefijo del remoto
}

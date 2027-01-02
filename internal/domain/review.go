package domain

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
	Kind   ReviewSignalKind
	Detail string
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

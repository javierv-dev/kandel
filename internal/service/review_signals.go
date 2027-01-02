package service

import (
	"path"
	"regexp"
	"strings"

	"github.com/javierv-dev/kandel/internal/domain"
)

var (
	// citedPath toma también comodines, "~" y ":" para poder descartar la ruta entera; si no, de
	// "runs/<slug>/a.json" quedaría un trozo que parece una ruta real.
	citedPath = regexp.MustCompile(`[\w.@~<>{}*$:-]*(?:[/\\][\w.@<>{}*$-]+)+`)
	// citedBranch exige un prefijo habitual: cualquier "a/b" daría demasiados falsos.
	citedBranch = regexp.MustCompile(`\b(?:feat|fix|hotfix|chore|refactor|release)/[\w.-]*\w`)
	// unfinishedWork no incluye "pendiente" suelto, demasiado común, ni "sin push", que suele ser una
	// instrucción del usuario y no trabajo a medias.
	unfinishedWork = regexp.MustCompile(`(?i)sin commit(?:ear|s)?\b|nada commiteado|sin mergear|no está en (?:master|main)\b|no integrado|pendiente (?:de )?(?:que|decidir|integrar|confirmar|confirmación|commit|elegir)\b|\*\*pendiente`)

	reviewExtensions = map[string]bool{
		".cs": true, ".css": true, ".go": true, ".html": true, ".java": true, ".js": true, ".json": true,
		".jsx": true, ".kt": true, ".md": true, ".mjs": true, ".php": true, ".ps1": true, ".py": true,
		".rb": true, ".rs": true, ".sh": true, ".sql": true, ".svelte": true, ".toml": true, ".ts": true,
		".tsv": true, ".tsx": true, ".txt": true, ".vue": true, ".yaml": true, ".yml": true,
	}
)

// reviewSignals busca en una memoria indicios de que quedó desactualizada, sin IA. El orden es
// estable: rutas, ramas y estado, cada uno según aparece en el texto.
func reviewSignals(m domain.Memory, repo domain.RepoSnapshot) []domain.ReviewSignal {
	text := m.Title + "\n" + m.Content
	var signals []domain.ReviewSignal
	seen := map[domain.ReviewSignal]bool{}
	add := func(kind domain.ReviewSignalKind, detail string) {
		s := domain.ReviewSignal{Kind: kind, Detail: detail}
		if !seen[s] {
			seen[s] = true
			signals = append(signals, s)
		}
	}
	for _, p := range citedPaths(text) {
		// Solo cuenta lo que estuvo en este repositorio: una memoria puede citar archivos de otro.
		if containsPath(repo.Deleted, p) && !containsPath(repo.Files, p) {
			add(domain.SignalPath, p)
		}
	}
	for _, b := range citedBranch.FindAllString(text, -1) {
		if !repo.Branches[b] && !hasDir(repo.Files, b) && !hasDir(repo.Deleted, b) && !reviewExtensions[path.Ext(b)] {
			add(domain.SignalBranch, b)
		}
	}
	for _, s := range unfinishedWork.FindAllString(text, -1) {
		add(domain.SignalState, strings.ToLower(strings.Trim(s, "* ")))
	}
	return signals
}

// citedPaths extrae las rutas relativas de archivos que nombra el texto, con "/".
func citedPaths(text string) []string {
	var out []string
	for _, loc := range citedPath.FindAllStringIndex(text, -1) {
		// Tras "/", "\" o una letra con tilde, lo encontrado es la cola de otra ruta o de una URL.
		if loc[0] > 0 && (text[loc[0]-1] == '/' || text[loc[0]-1] == '\\' || text[loc[0]-1] >= 0x80) {
			continue
		}
		p := strings.ReplaceAll(strings.TrimRight(text[loc[0]:loc[1]], "."), `\`, "/")
		p = strings.TrimPrefix(p, "./")
		if strings.HasPrefix(p, "/") || strings.ContainsAny(p, "~<>{}*$:") || !reviewExtensions[path.Ext(p)] {
			continue
		}
		out = append(out, p)
	}
	return out
}

// containsPath indica si p está en paths, completa o como final de otra: las memorias suelen citar
// rutas parciales, y así un archivo que solo cambió de carpeta no cuenta como perdido.
func containsPath(paths map[string]bool, p string) bool {
	if paths[p] {
		return true
	}
	for candidate := range paths {
		if strings.HasSuffix(candidate, "/"+p) {
			return true
		}
	}
	return false
}

func hasDir(paths map[string]bool, dir string) bool {
	for p := range paths {
		if strings.HasPrefix(p, dir+"/") {
			return true
		}
	}
	return false
}

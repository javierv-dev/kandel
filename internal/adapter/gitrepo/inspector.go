// Package gitrepo lee de un repositorio Git lo que la revisión de memorias necesita. Solo consulta.
package gitrepo

import (
	"context"
	"fmt"
	"os/exec"
	"strings"

	"github.com/javierv-dev/kandel/internal/domain"
)

// Inspector cumple ports.RepoInspector con la CLI de git.
type Inspector struct{}

// Snapshot describe el repositorio que contiene dir. Falla si dir no está en uno.
func (Inspector) Snapshot(ctx context.Context, dir string) (domain.RepoSnapshot, error) {
	root, err := git(ctx, dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return domain.RepoSnapshot{}, err
	}
	snap := domain.RepoSnapshot{Root: strings.TrimSpace(root), Branches: map[string]bool{}}

	// Incluye lo nuevo sin commit: un archivo recién creado existe aunque Git no lo siga.
	files, err := git(ctx, snap.Root, "ls-files", "-z", "--cached", "--others", "--exclude-standard")
	if err != nil {
		return domain.RepoSnapshot{}, err
	}
	snap.Files = set(files)

	// --no-renames: sin él, un archivo movido no figura como borrado en su ruta vieja.
	deleted, err := git(ctx, snap.Root, "log", "--all", "--no-renames", "--diff-filter=D", "--name-only", "--format=", "-z")
	if err != nil {
		return domain.RepoSnapshot{}, err
	}
	snap.Deleted = set(deleted)

	refs, err := git(ctx, snap.Root, "for-each-ref", "--format=%(refname)", "refs/heads", "refs/remotes")
	if err != nil {
		return domain.RepoSnapshot{}, err
	}
	for _, ref := range strings.Fields(refs) {
		if name, ok := strings.CutPrefix(ref, "refs/heads/"); ok {
			snap.Branches[name] = true
		} else if _, name, ok := strings.Cut(strings.TrimPrefix(ref, "refs/remotes/"), "/"); ok {
			snap.Branches[name] = true
		}
	}
	// Con HEAD suelto falla: se deja vacío.
	if branch, err := git(ctx, snap.Root, "symbolic-ref", "--short", "-q", "HEAD"); err == nil {
		snap.CurrentBranch = strings.TrimSpace(branch)
	}
	return snap, nil
}

func set(nulSeparated string) map[string]bool {
	out := map[string]bool{}
	for _, item := range strings.Split(nulSeparated, "\x00") {
		if item = strings.TrimSpace(item); item != "" {
			out[item] = true
		}
	}
	return out
}

func git(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	hideWindow(cmd)
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s en %q: %w", args[0], dir, err)
	}
	return string(out), nil
}

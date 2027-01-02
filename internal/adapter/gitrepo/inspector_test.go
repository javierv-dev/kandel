package gitrepo

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestSnapshot(t *testing.T) {
	dir := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	write := func(name string) {
		t.Helper()
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("contenido de "+name), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	run("init", "-q", "-b", "main")
	write("viejo/año.md")
	write("queda.md")
	run("add", ".")
	run("commit", "-q", "-m", "uno")
	run("branch", "feat/viva")
	if err := os.MkdirAll(filepath.Join(dir, "nuevo"), 0o755); err != nil {
		t.Fatal(err)
	}
	run("mv", "viejo/año.md", "nuevo/año.md")
	run("commit", "-q", "-m", "mover")
	write("sin-commit.md")

	// Desde una subcarpeta: las rutas siguen siendo relativas a la raíz.
	snap, err := Inspector{}.Snapshot(context.Background(), filepath.Join(dir, "nuevo"))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"queda.md", "nuevo/año.md", "sin-commit.md"} {
		if !snap.Files[f] {
			t.Errorf("falta %q en Files: %v", f, snap.Files)
		}
	}
	if !snap.Deleted["viejo/año.md"] || len(snap.Deleted) != 1 {
		t.Errorf("Deleted = %v, se esperaba solo viejo/año.md", snap.Deleted)
	}
	if !snap.Branches["feat/viva"] || snap.CurrentBranch != "main" {
		t.Errorf("ramas = %v, actual = %q", snap.Branches, snap.CurrentBranch)
	}
}

func TestSnapshotOutsideRepoFails(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("GIT_CEILING_DIRECTORIES", filepath.Dir(dir))
	if _, err := (Inspector{}).Snapshot(context.Background(), dir); err == nil {
		t.Error("fuera de un repositorio debe fallar")
	}
}

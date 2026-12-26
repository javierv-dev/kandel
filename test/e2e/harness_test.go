//go:build e2e

// Package e2e prueba el binario compilado con dos PC simuladas y un hub.
//
//	export GOTMPDIR='<repo>\.go-tmp'
//	go test -tags e2e -exec 'env -u GOTMPDIR' ./test/e2e/...
//
// E2E_OLD_KANDEL=<copia de kandel.exe 9.12.1> activa las pruebas de compatibilidad.
package e2e

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

const (
	testToken = "token-de-prueba-e2e-0123456789-abcdefghij"
	// marker va en todos los textos: permite buscar memorias dentro de cualquier archivo.
	marker  = "MARCAE2E"
	project = "e2e"

	relay  = "relay"
	backup = "backup"
	// legacy arranca el hub sin --mode, como lo hace la versión publicada.
	legacy = ""
)

var bothModes = []string{relay, backup}

var (
	repoRoot  string
	binDir    string
	buildOnce sync.Once
	newBinary string
	buildErr  error

	procMu  sync.Mutex
	started []*proc
)

func TestMain(m *testing.M) {
	os.Exit(runMain(m))
}

func runMain(m *testing.M) int {
	wd, err := os.Getwd()
	if err != nil {
		fmt.Println(err)
		return 1
	}
	repoRoot = filepath.Dir(filepath.Dir(wd))
	before := realDataStat()
	tmp := filepath.Join(repoRoot, ".go-tmp")
	if err := os.MkdirAll(tmp, 0o755); err != nil {
		fmt.Println(err)
		return 1
	}
	if binDir, err = os.MkdirTemp(tmp, "e2e-bin-"); err != nil {
		fmt.Println(err)
		return 1
	}

	code := m.Run()

	alive := 0
	procMu.Lock()
	for _, p := range started {
		if !p.exited() {
			alive++
			_ = p.cmd.Process.Kill()
		}
	}
	total := len(started)
	procMu.Unlock()
	fmt.Printf("e2e: %d proceso(s) iniciado(s), %d sin terminar al final\n", total, alive)
	if alive > 0 {
		code = 1
	}
	after := realDataStat()
	fmt.Printf("e2e: ~/.kandel antes:   %s\ne2e: ~/.kandel después: %s\n", before, after)
	if before != after {
		fmt.Println("e2e: ¡cambió la configuración o el hub.db reales!")
		code = 1
	}
	_ = os.RemoveAll(binDir)
	return code
}

// realDataStat resume tamaño y fecha de la configuración y el hub.db reales, sin abrirlos.
func realDataStat() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return "sin carpeta de usuario"
	}
	paths, _ := filepath.Glob(filepath.Join(home, ".kandel", "config*"))
	paths = append(paths, filepath.Join(home, ".kandel", "hub.db"))
	var out []string
	for _, p := range paths {
		if info, err := os.Stat(p); err == nil {
			out = append(out, fmt.Sprintf("%s=%d@%s", filepath.Base(p), info.Size(), info.ModTime().Format(time.RFC3339Nano)))
		}
	}
	return strings.Join(out, " ")
}

func currentBinary(t *testing.T) string {
	t.Helper()
	buildOnce.Do(func() {
		newBinary = filepath.Join(binDir, exeName("kandel"))
		cmd := exec.Command("go", "build", "-o", newBinary, "./cmd/kandel")
		cmd.Dir = repoRoot
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOTMPDIR="+filepath.Join(repoRoot, ".go-tmp"))
		if out, err := cmd.CombinedOutput(); err != nil {
			buildErr = fmt.Errorf("compilar kandel: %v\n%s", err, out)
		}
	})
	if buildErr != nil {
		t.Fatal(buildErr)
	}
	return newBinary
}

func exeName(name string) string {
	if runtime.GOOS == "windows" {
		return name + ".exe"
	}
	return name
}

func freePort(t *testing.T) int {
	t.Helper()
	for {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		port := l.Addr().(*net.TCPAddr).Port
		l.Close()
		// Los puertos del daemon y del hub reales no se usan nunca.
		if port != 8765 && port != 8766 {
			return port
		}
	}
}

// world es el entorno temporal de un escenario: un hub y las PC que hagan falta.
type world struct {
	t          *testing.T
	root       string
	hubPort    int
	closedPort int
}

func newWorld(t *testing.T) *world {
	t.Helper()
	return &world{t: t, root: t.TempDir(), hubPort: freePort(t), closedPort: freePort(t)}
}

// node es una máquina simulada, con carpetas y binario propios.
type node struct {
	w     *world
	name  string
	bin   string
	port  int
	extra []string
}

func (w *world) node(name, bin string, extra ...string) *node {
	w.t.Helper()
	n := &node{w: w, name: name, bin: bin, port: freePort(w.t), extra: extra}
	for _, dir := range []string{n.home(), n.data(), n.logs(), n.temp()} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			w.t.Fatal(err)
		}
	}
	return n
}

func (n *node) base() string { return filepath.Join(n.w.root, n.name) }
func (n *node) home() string { return filepath.Join(n.base(), "home") }
func (n *node) data() string { return filepath.Join(n.base(), "data") }
func (n *node) logs() string { return filepath.Join(n.base(), "logs") }
func (n *node) temp() string { return filepath.Join(n.base(), "tmp") }

// env es el ÚNICO lugar que arma el entorno de un proceso kandel. No hereda ninguna variable
// KANDEL_* y falla si alguna carpeta queda fuera de la temporal del escenario.
func (n *node) env(extra ...string) []string {
	t := n.w.t
	dirs := map[string]string{
		"USERPROFILE": n.home(), "HOME": n.home(), "APPDATA": n.home(), "LOCALAPPDATA": n.home(),
		"KANDEL_DATA_DIR": n.data(), "KANDEL_LOG_DIR": n.logs(), "TEMP": n.temp(), "TMP": n.temp(),
	}
	env := []string{}
	for key, dir := range dirs {
		rel, err := filepath.Rel(n.w.root, dir)
		if err != nil || !filepath.IsLocal(rel) {
			t.Errorf("%s=%q queda fuera de la carpeta temporal %q", key, dir, n.w.root)
			panic("entorno sin aislar: se detiene la suite antes de ejecutar nada")
		}
		env = append(env, key+"="+dir)
	}
	if n.port == 8765 || n.port == 8766 {
		panic("puerto reservado para los datos reales")
	}
	system := os.Getenv("SYSTEMROOT")
	env = append(env,
		"SYSTEMROOT="+system,
		"PATH="+filepath.Join(system, "System32"),
		"KANDEL_PORT="+strconv.Itoa(n.port),
		"KANDEL_UPDATE_CHECK=off",
		fmt.Sprintf("KANDEL_OLLAMA_HOST=http://127.0.0.1:%d", n.w.closedPort),
		"KANDEL_BACKFILL_INTERVAL=0",
		fmt.Sprintf("KANDEL_SYNC_URL=http://127.0.0.1:%d", n.w.hubPort),
		"KANDEL_SYNC_TOKEN="+testToken,
	)
	return append(append(env, n.extra...), extra...)
}

func (n *node) command(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, n.bin, args...)
	cmd.Env = n.env()
	cmd.Dir = n.home()
	return cmd
}

// run ejecuta un comando de kandel y devuelve su salida.
func (n *node) run(args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	p := &proc{cmd: n.command(ctx, args...), done: make(chan struct{})}
	var out bytes.Buffer
	p.cmd.Stdout, p.cmd.Stderr = &out, &out
	if err := p.start(); err != nil {
		return "", err
	}
	<-p.done
	return out.String(), p.err
}

func (n *node) mustRun(args ...string) string {
	n.w.t.Helper()
	out, err := n.run(args...)
	if err != nil {
		n.w.t.Fatalf("%s: kandel %s: %v\n%s", n.name, strings.Join(args, " "), err, out)
	}
	return out
}

func (n *node) sync() string {
	n.w.t.Helper()
	out := n.mustRun("sync")
	n.w.t.Logf("%s sync: %s", n.name, strings.TrimSpace(out))
	return out
}

type proc struct {
	cmd  *exec.Cmd
	done chan struct{}
	err  error
}

func (p *proc) start() error {
	if err := p.cmd.Start(); err != nil {
		return err
	}
	procMu.Lock()
	started = append(started, p)
	procMu.Unlock()
	go func() {
		p.err = p.cmd.Wait()
		close(p.done)
	}()
	return nil
}

func (p *proc) exited() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

// stop pide un apagado ordenado y, si no llega, mata el proceso iniciado aquí.
func (p *proc) stop(t *testing.T) {
	if p.exited() {
		return
	}
	if err := interrupt(p.cmd.Process); err == nil {
		select {
		case <-p.done:
			return
		case <-time.After(5 * time.Second):
		}
	}
	t.Logf("PID %d: sin apagado ordenado, se mata", p.cmd.Process.Pid)
	_ = p.cmd.Process.Kill()
	<-p.done
}

// server arranca un proceso de larga duración y espera a que responda en url.
func (n *node) server(url string, args ...string) *proc {
	t := n.w.t
	t.Helper()
	logPath := filepath.Join(n.logs(), "server.log")
	logFile, err := os.OpenFile(logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	p := &proc{cmd: n.command(context.Background(), args...), done: make(chan struct{})}
	p.cmd.Stdout, p.cmd.Stderr = logFile, logFile
	detach(p.cmd)
	if err := p.start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		p.stop(t)
		logFile.Close()
		if t.Failed() {
			out, _ := os.ReadFile(logPath)
			t.Logf("registro de %s:\n%s", n.name, out)
		}
	})
	client := http.Client{Timeout: time.Second}
	waitFor(t, 20*time.Second, "que responda "+url, func() bool {
		if p.exited() {
			out, _ := os.ReadFile(logPath)
			t.Fatalf("%s terminó al arrancar: %v\n%s", n.name, p.err, out)
		}
		resp, err := client.Get(url)
		if err != nil {
			return false
		}
		resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	})
	return p
}

func (n *node) daemon() *proc {
	n.w.t.Helper()
	return n.server(fmt.Sprintf("http://127.0.0.1:%d/health", n.port), "serve")
}

// hub es la máquina que hospeda el change-feed.
type hub struct {
	*node
	mode string
	p    *proc
}

func (w *world) hub(bin, mode string) *hub {
	w.t.Helper()
	h := &hub{node: w.node("hub", bin,
		fmt.Sprintf("KANDEL_SYNC_HUB_ADDR=127.0.0.1:%d", w.hubPort),
		// Todas las máquinas comparten la IP 127.0.0.1: sin esto, el límite por IP falsea la prueba.
		"KANDEL_SYNC_HUB_RATE=0"), mode: mode}
	h.start()
	return h
}

func (h *hub) start() {
	h.w.t.Helper()
	args := []string{"serve", "--sync-hub"}
	if h.mode != legacy {
		args = append(args, "--mode", h.mode)
	}
	h.p = h.server(fmt.Sprintf("http://127.0.0.1:%d/healthz", h.w.hubPort), args...)
}

func (h *hub) stop()    { h.p.stop(h.w.t) }
func (h *hub) restart() { h.w.t.Helper(); h.stop(); h.start() }

// mcpCall invoca una herramienta mem_* por MCP sobre stdio, en una sesión propia.
func (n *node) mcpCall(tool string, args map[string]any) map[string]any {
	t := n.w.t
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	p := &proc{cmd: n.command(ctx, "mcp"), done: make(chan struct{})}
	stdin, err := p.cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	reader, writer := io.Pipe()
	var stderr bytes.Buffer
	p.cmd.Stdout, p.cmd.Stderr = writer, &stderr
	if err := p.start(); err != nil {
		t.Fatal(err)
	}
	go func() { <-p.done; writer.Close() }()
	defer func() {
		stdin.Close()
		go func() { _, _ = io.Copy(io.Discard, reader) }()
		select {
		case <-p.done:
		case <-time.After(10 * time.Second):
			_ = p.cmd.Process.Kill()
			<-p.done
		}
	}()

	send := func(msg map[string]any) {
		msg["jsonrpc"] = "2.0"
		data, _ := json.Marshal(msg)
		if _, err := stdin.Write(append(data, '\n')); err != nil {
			t.Fatalf("%s: escribir al MCP: %v\n%s", n.name, err, stderr.String())
		}
	}
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 0, 1<<20), 1<<20)
	type response struct {
		ID     int `json:"id"`
		Result struct {
			IsError bool `json:"isError"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
		Error *struct{ Message string } `json:"error"`
	}
	receive := func(id int) response {
		for scanner.Scan() {
			var r response
			if json.Unmarshal(scanner.Bytes(), &r) == nil && r.ID == id {
				return r
			}
		}
		t.Fatalf("%s: el MCP cerró sin responder %s: %s", n.name, tool, stderr.String())
		return response{}
	}
	send(map[string]any{"id": 1, "method": "initialize", "params": map[string]any{
		"protocolVersion": "2024-11-05", "capabilities": map[string]any{},
		"clientInfo": map[string]any{"name": "e2e", "version": "1"}}})
	receive(1)
	send(map[string]any{"method": "notifications/initialized"})
	send(map[string]any{"id": 2, "method": "tools/call", "params": map[string]any{"name": tool, "arguments": args}})
	r := receive(2)
	if r.Error != nil || r.Result.IsError || len(r.Result.Content) == 0 {
		t.Fatalf("%s: %s(%v) falló: %+v", n.name, tool, args, r)
	}
	out := map[string]any{}
	if err := json.Unmarshal([]byte(r.Result.Content[0].Text), &out); err != nil {
		t.Fatalf("%s: respuesta de %s: %v: %s", n.name, tool, err, r.Result.Content[0].Text)
	}
	return out
}

// Los títulos identifican cada memoria dentro de un escenario; el texto lleva la marca.
func title(name string) string   { return marker + " título " + name }
func content(text string) string { return marker + " contenido " + text }

func (n *node) save(name string) {
	n.w.t.Helper()
	n.mcpCall("mem_save", map[string]any{"title": title(name), "content": content(name), "project": project})
}

func (n *node) update(name, text string) {
	n.w.t.Helper()
	n.mcpCall("mem_update", map[string]any{"id": n.id(name), "content": content(text)})
}

func (n *node) delete(name string) {
	n.w.t.Helper()
	n.mcpCall("mem_delete", map[string]any{"id": n.id(name)})
}

func (n *node) restore(name string) {
	n.w.t.Helper()
	n.mcpCall("mem_restore", map[string]any{"id": n.id(name)})
}

// api usa la API HTTP del daemon, que debe estar en marcha.
func (n *node) api(method, path string, body any, want int) {
	t := n.w.t
	t.Helper()
	data, _ := json.Marshal(body)
	req, err := http.NewRequest(method, fmt.Sprintf("http://127.0.0.1:%d%s", n.port, path), bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	client := http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s: %s %s: %v", n.name, method, path, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != want {
		out, _ := io.ReadAll(resp.Body)
		t.Fatalf("%s: %s %s = %d, se esperaba %d: %s", n.name, method, path, resp.StatusCode, want, out)
	}
}

// query lee kandel.db en modo solo lectura, con el mismo controlador que usa el producto.
func (n *node) query(query string, scan func(*sql.Rows) error, args ...any) {
	t := n.w.t
	t.Helper()
	path := strings.ReplaceAll(filepath.ToSlash(filepath.Join(n.data(), "kandel.db")), " ", "%20")
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.Query(query, args...)
	if err != nil {
		t.Fatalf("%s: %s: %v", n.name, query, err)
	}
	defer rows.Close()
	for rows.Next() {
		if err := scan(rows); err != nil {
			t.Fatal(err)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
}

type memory struct {
	Title, Content string
	Deleted        bool
}

// snapshot devuelve las memorias de la PC por sync_id, incluidas las borradas.
func (n *node) snapshot() map[string]memory {
	n.w.t.Helper()
	out := map[string]memory{}
	n.query(`SELECT COALESCE(sync_id,''), title, content, deleted_at IS NOT NULL FROM memories`, func(r *sql.Rows) error {
		var key string
		var m memory
		err := r.Scan(&key, &m.Title, &m.Content, &m.Deleted)
		if _, dup := out[key]; dup || key == "" {
			n.w.t.Errorf("%s: sync_id vacío o repetido: %q (%s)", n.name, key, m.Title)
		}
		out[key] = m
		return err
	})
	return out
}

func (n *node) find(name string) (memory, bool) {
	n.w.t.Helper()
	var found []memory
	for _, m := range n.snapshot() {
		if m.Title == title(name) {
			found = append(found, m)
		}
	}
	if len(found) > 1 {
		n.w.t.Fatalf("%s: la memoria %q está duplicada: %+v", n.name, name, found)
	}
	if len(found) == 0 {
		return memory{}, false
	}
	return found[0], true
}

func (n *node) id(name string) int64 {
	n.w.t.Helper()
	var id int64
	n.query(`SELECT id FROM memories WHERE title = ?`, func(r *sql.Rows) error { return r.Scan(&id) }, title(name))
	if id == 0 {
		n.w.t.Fatalf("%s: no tiene la memoria %q", n.name, name)
	}
	return id
}

func (n *node) live(name, text string) {
	n.w.t.Helper()
	m, ok := n.find(name)
	if !ok || m.Deleted || m.Content != content(text) {
		n.w.t.Errorf("%s: %q debía estar viva con %q; está=%v %+v", n.name, name, text, ok, m)
	}
}

func (n *node) deleted(name string) {
	n.w.t.Helper()
	if m, ok := n.find(name); !ok || !m.Deleted {
		n.w.t.Errorf("%s: %q debía estar borrada; está=%v %+v", n.name, name, ok, m)
	}
}

// notLive vale tanto para una memoria borrada como para una que nunca llegó.
func (n *node) notLive(name string) {
	n.w.t.Helper()
	if m, ok := n.find(name); ok && !m.Deleted {
		n.w.t.Errorf("%s: %q no debía estar viva: %+v", n.name, name, m)
	}
}

func (n *node) conflicts() int {
	n.w.t.Helper()
	count := 0
	n.query(`SELECT COUNT(*) FROM sync_conflicts`, func(r *sql.Rows) error { return r.Scan(&count) })
	return count
}

func liveOnly(all map[string]memory) map[string]memory {
	out := map[string]memory{}
	for k, m := range all {
		if !m.Deleted {
			out[k] = m
		}
	}
	return out
}

func diff(a, b map[string]memory) string {
	var out []string
	for k, m := range a {
		if other, ok := b[k]; !ok || other != m {
			out = append(out, fmt.Sprintf("  %s: primera=%+v segunda=%+v (está=%v)", k, m, other, ok))
		}
	}
	for k, m := range b {
		if _, ok := a[k]; !ok {
			out = append(out, fmt.Sprintf("  %s: solo en la segunda: %+v", k, m))
		}
	}
	return strings.Join(out, "\n")
}

func same(t *testing.T, a, b *node) {
	t.Helper()
	sa, sb := a.snapshot(), b.snapshot()
	if d := diff(sa, sb); d != "" || len(sa) == 0 {
		t.Errorf("%s y %s difieren (%d y %d memorias):\n%s", a.name, b.name, len(sa), len(sb), d)
	}
}

func sameLive(t *testing.T, a, b *node) {
	t.Helper()
	sa, sb := liveOnly(a.snapshot()), liveOnly(b.snapshot())
	if d := diff(sa, sb); d != "" || len(sa) == 0 {
		t.Errorf("las memorias vivas de %s y %s difieren (%d y %d):\n%s", a.name, b.name, len(sa), len(sb), d)
	}
}

// converge sincroniza A, B y otra vez A: así ambas envían y reciben todo.
func converge(a, b *node) {
	a.w.t.Helper()
	a.sync()
	b.sync()
	a.sync()
}

func waitFor(t *testing.T, limit time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(limit)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("se agotó la espera (%s) de %s", limit, what)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// nextSecond espera al segundo siguiente: las fechas se guardan con precisión de segundos.
func nextSecond() {
	start := time.Now().Truncate(time.Second)
	for !time.Now().Truncate(time.Second).After(start) {
		time.Sleep(20 * time.Millisecond)
	}
}

// filesWithMarker lista los archivos bajo dir que contienen la marca de las memorias.
func filesWithMarker(t *testing.T, dir string) (all, marked []string) {
	t.Helper()
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, path)
		all = append(all, rel)
		if bytes.Contains(data, []byte(marker)) {
			marked = append(marked, rel)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return all, marked
}

func forModes(t *testing.T, modes []string, fn func(t *testing.T, w *world, h *hub, bin, mode string)) {
	t.Helper()
	for _, mode := range modes {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			bin := currentBinary(t)
			w := newWorld(t)
			fn(t, w, w.hub(bin, mode), bin, mode)
		})
	}
}

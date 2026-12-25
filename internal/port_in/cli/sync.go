package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"strings"

	"github.com/javierv-dev/kandel/internal/config"
	"github.com/javierv-dev/kandel/internal/domain"
	"github.com/javierv-dev/kandel/internal/service"
)

// syncCmd sincroniza la memoria contra el hub (modelo change-feed). Sin flags hace push + pull; con
// --push o --pull hace solo esa dirección. El subcomando `conflicts` gestiona las ediciones
// concurrentes detectadas (§6.5): listarlas y resolverlas.
type syncCmd struct{}

func init() { register(syncCmd{}) }

func (syncCmd) Name() string     { return "sync" }
func (syncCmd) Synopsis() string { return "sincroniza la memoria con el hub (push + pull)" }

func (syncCmd) Run(ctx context.Context, args []string, app *App) error {
	// Subcomandos: conflicts (todo local) y status (diagnóstico, no cambia datos).
	if len(args) > 0 {
		switch args[0] {
		case "conflicts":
			return runConflicts(ctx, args[1:], app)
		case "status":
			return runSyncStatus(ctx, app)
		}
	}

	fs := flag.NewFlagSet("sync", flag.ContinueOnError)
	fs.SetOutput(app.Err)
	onlyPush := fs.Bool("push", false, "solo subir lo local (no bajar)")
	onlyPull := fs.Bool("pull", false, "solo bajar lo ajeno (no subir)")
	full := fs.Bool("full", false, "reposición completa: publica TODAS las memorias y baja el feed entero desde 0")
	fs.Usage = func() {
		fmt.Fprintln(app.Err, "uso: kandel sync [--push | --pull | --full]")
		fmt.Fprintln(app.Err, "     kandel sync status")
		fmt.Fprintln(app.Err, "     kandel sync conflicts [--take <sync_id> | --keep <sync_id>]")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *full && (*onlyPush || *onlyPull) {
		return errors.New("--full ya sube y baja: no lo combines con --push ni --pull")
	}

	if err := requireSyncConfig(); err != nil {
		return err
	}
	warnWeakToken(app)

	// Sin flags (o con ambos) hace las dos direcciones; un solo flag limita a esa dirección.
	both := *onlyPush == *onlyPull
	rep, err := app.Sync.Sync(ctx, service.SyncOptions{
		Push: both || *onlyPush,
		Pull: both || *onlyPull,
		Full: *full,
	})
	if err != nil {
		return err
	}

	doPush, doPull := both || *onlyPush || *full, both || *onlyPull || *full
	switch {
	case doPush && doPull:
		fmt.Fprintf(app.Out, "sincronizado: %d subida(s), %d bajada(s)\n", rep.Pushed, rep.Pull.Applied)
	case doPush:
		fmt.Fprintf(app.Out, "subidas %d fila(s)\n", rep.Pushed)
	default:
		fmt.Fprintf(app.Out, "bajadas %d fila(s)\n", rep.Pull.Applied)
	}
	if rep.FullReason != "" && (rep.FullPushed > 0 || *full) {
		fmt.Fprintf(app.Out, "reposición completa (%s): %d memoria(s) publicada(s) en el hub\n", rep.FullReason, rep.FullPushed)
	}
	if rep.Pull.Conflicts > 0 {
		fmt.Fprintf(app.Out, "⚠️ %d edición(es) concurrente(s): se editó aquí y en otra máquina a la vez (NO se pisó nada). "+
			"Revisa con `kandel sync conflicts`\n", rep.Pull.Conflicts)
	}
	if rep.Pull.SchemaDrift > 0 {
		fmt.Fprintf(app.Out, "⚠️ %d memoria(s) traen campos de una versión más nueva de kandel (se preservan intactos; considera actualizar este binario)\n", rep.Pull.SchemaDrift)
	}
	return nil
}

// runSyncStatus muestra la configuración del sync, el estado local (pendientes, cursor, conflictos) y
// si el hub responde. No cambia nada: sirve para diagnosticar antes de sincronizar.
func runSyncStatus(ctx context.Context, app *App) error {
	rawURL := strings.TrimSpace(config.Resolve(config.SyncURL))
	token := strings.TrimSpace(config.Resolve(config.SyncToken))
	fmt.Fprintf(app.Out, "hub:        %s\n", orUnset(rawURL))
	fmt.Fprintf(app.Out, "token:      %s\n", describeToken(token))
	fmt.Fprintf(app.Out, "automático: %s\n", autoSyncLabel())
	if rawURL == "" || token == "" {
		return requireSyncConfig()
	}
	if err := config.ValidateSyncURL(rawURL); err != nil {
		return err
	}

	st, err := app.Sync.Status(ctx)
	if err != nil {
		return err
	}
	if st.HubErr != nil {
		fmt.Fprintf(app.Out, "conexión:   ❌ el hub no responde: %v\n", st.HubErr)
	} else {
		fmt.Fprintln(app.Out, "conexión:   ✅ el hub responde")
		fmt.Fprintf(app.Out, "modo:       %s\n", hubModeLabel(st.HubMode))
	}
	fmt.Fprintf(app.Out, "pendientes: %d memoria(s) por subir", st.PendingMemories)
	if st.PendingOther > 0 {
		fmt.Fprintf(app.Out, " (+%d mutación(es) de sesiones/prompts que no viajan)", st.PendingOther)
	}
	fmt.Fprintln(app.Out)
	if st.Cursor == 0 {
		fmt.Fprintln(app.Out, "cursor:     0 (todavía no se bajó nada de este hub)")
	} else {
		fmt.Fprintf(app.Out, "cursor:     %d\n", st.Cursor)
	}
	fmt.Fprintf(app.Out, "publicado:  %s\n", publishedLabel(st))
	if st.Conflicts > 0 {
		fmt.Fprintf(app.Out, "conflictos: ⚠️ %d pendiente(s): revisa con `kandel sync conflicts`\n", st.Conflicts)
	} else {
		fmt.Fprintln(app.Out, "conflictos: ninguno")
	}
	return nil
}

// hubModeLabel describe el modo que informa el hub.
func hubModeLabel(mode string) string {
	switch mode {
	case config.HubModeRelay:
		return "relay (puente: guarda en RAM y se vacía al apagarlo)"
	case config.HubModeBackup:
		return "backup (respaldo: guarda en disco)"
	case "":
		return "sin informar (hub anterior)"
	default:
		// Viene de la red: %q neutraliza caracteres de control.
		return fmt.Sprintf("%q (desconocido para esta versión)", mode)
	}
}

// publishedLabel dice si el hub ya recibió todas las memorias de esta máquina. Se basa en lo guardado
// en la última sincronización: un hub reiniciado después no se nota hasta sincronizar de nuevo.
func publishedLabel(st service.SyncStatus) string {
	// Sin modo informado, el hub es anterior (respondió) o no se sabe qué es (caído y con un cursor bajado
	// de un hub que no se identificaba).
	if st.HubMode == "" && (st.HubErr == nil || (st.HubID == "" && st.Cursor > 0)) {
		return "no se puede saber (hub anterior: no se identifica)"
	}
	if st.HubID == "" || st.PublishedHubID != st.HubID {
		return "no (el próximo `kandel sync` publicará todas las memorias)"
	}
	return "sí, según la última sincronización (si el hub se reinició después, `kandel sync` las publica de nuevo)"
}

// minStrongTokenLen es la longitud mínima de un token razonable. `kandel config gen-token` genera 43
// caracteres (256 bits); por debajo de 32 es probablemente escrito a mano.
const minStrongTokenLen = 32

// warnWeakToken avisa (sin bloquear) si el sync_token parece escrito a mano: es el único control de
// acceso al hub, así que uno corto es adivinable.
func warnWeakToken(app *App) {
	if len(strings.TrimSpace(config.Resolve(config.SyncToken))) < minStrongTokenLen {
		fmt.Fprintln(app.Err, "⚠️ el sync_token es corto: es el único control de acceso al hub. "+
			"Genera uno fuerte con `kandel config gen-token` y ponlo igual en todas tus máquinas.")
	}
}

// describeToken describe el token sin mostrarlo.
func describeToken(token string) string {
	switch {
	case token == "":
		return "(sin definir)"
	case len(token) < minStrongTokenLen:
		return fmt.Sprintf("definido, %d caracteres (huella %s) ⚠️ débil: usa `kandel config gen-token`", len(token), tokenFingerprint(token))
	default:
		return fmt.Sprintf("definido, %d caracteres (huella %s)", len(token), tokenFingerprint(token))
	}
}

// tokenFingerprint es una huella corta del token (8 hex de su SHA-256) para comparar entre máquinas
// que todas usan el MISMO token sin mostrarlo: un token distinto no da error, abre otro espacio vacío
// en el hub y las máquinas dejan de verse sin aviso.
func tokenFingerprint(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:4])
}

// autoSyncLabel describe si los disparadores automáticos están activos.
func autoSyncLabel() string {
	if config.AutoSyncEnabled() {
		return "activo (push al cerrar sesión, pull al iniciar, timer del daemon)"
	}
	return "inactivo (solo manual; actívalo con `kandel config set sync_auto true`)"
}

func orUnset(v string) string {
	if v == "" {
		return "(sin definir)"
	}
	return v
}

// runConflicts lista o resuelve los conflictos de edición concurrente. Sin flags lista; --take aplica
// la versión remota de esa memoria; --keep conserva la local (descarta la remota de la bandeja).
func runConflicts(ctx context.Context, args []string, app *App) error {
	fs := flag.NewFlagSet("sync conflicts", flag.ContinueOnError)
	fs.SetOutput(app.Err)
	take := fs.String("take", "", "resuelve tomando la versión remota de esa memoria (sync_id)")
	keep := fs.String("keep", "", "resuelve conservando la versión local de esa memoria (sync_id)")
	fs.Usage = func() {
		fmt.Fprintln(app.Err, "uso: kandel sync conflicts [--take <sync_id> | --keep <sync_id>]")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return err
	}

	if *take != "" && *keep != "" {
		return errors.New("usa solo uno: --take o --keep")
	}
	if *take != "" {
		if err := app.Sync.ResolveConflict(ctx, *take, true); err != nil {
			return err
		}
		fmt.Fprintf(app.Out, "conflicto de %s resuelto: se tomó la versión remota\n", *take)
		return nil
	}
	if *keep != "" {
		if err := app.Sync.ResolveConflict(ctx, *keep, false); err != nil {
			return err
		}
		fmt.Fprintf(app.Out, "conflicto de %s resuelto: se conservó la versión local\n", *keep)
		return nil
	}

	// Sin flags: listar.
	list, err := app.Sync.ListConflicts(ctx)
	if err != nil {
		return err
	}
	if len(list) == 0 {
		fmt.Fprintln(app.Out, "no hay ediciones concurrentes pendientes")
		return nil
	}
	fmt.Fprintf(app.Out, "%d edición(es) concurrente(s) pendiente(s):\n", len(list))
	for _, c := range list {
		fmt.Fprintf(app.Out, "- %s%s (remota: %s)\n", c.SyncID, projectSuffix(c.Project), incomingTitle(c))
	}
	fmt.Fprintln(app.Out, "resuelve con: kandel sync conflicts --take <sync_id> | --keep <sync_id>")
	return nil
}

// incomingTitle intenta leer el título de la memoria remota del payload para mostrarlo; si no puede,
// describe la operación.
func incomingTitle(c domain.SyncConflict) string {
	if c.IncomingOp == domain.SyncOpDelete {
		return "borrada en la otra máquina"
	}
	var m domain.Memory
	if err := json.Unmarshal(c.Incoming, &m); err != nil || strings.TrimSpace(m.Title) == "" {
		return "cambio remoto"
	}
	return m.Title
}

// projectSuffix devuelve " [proyecto]" si hay proyecto, o vacío.
func projectSuffix(project string) string {
	if strings.TrimSpace(project) == "" {
		return ""
	}
	return " [" + project + "]"
}

// requireSyncConfig valida que el sync esté configurado (URL del hub + token) y que la URL use un
// transporte seguro (https:// en remoto, http:// solo en loopback).
func requireSyncConfig() error {
	rawURL := strings.TrimSpace(config.Resolve(config.SyncURL))
	if rawURL == "" || strings.TrimSpace(config.Resolve(config.SyncToken)) == "" {
		return errors.New("sync no configurado: define KANDEL_SYNC_URL y KANDEL_SYNC_TOKEN " +
			"(o `kandel config set sync_url <url>` y `kandel config set sync_token <token>`)")
	}
	return config.ValidateSyncURL(rawURL)
}

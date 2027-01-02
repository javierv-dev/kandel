package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	nethttp "net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/javierv-dev/kandel/internal/config"
	"github.com/javierv-dev/kandel/internal/hub"
	httpadapter "github.com/javierv-dev/kandel/internal/port_in/http"
)

// defaultBackfillInterval es cada cuánto el daemon barre las memorias guardadas sin vector (p. ej.
// con Ollama caído) y las reembebe. config lo sobreescribe (backfill_interval); "0" lo desactiva.
const defaultBackfillInterval = 2 * time.Minute

// defaultSyncInterval es cada cuánto sincroniza el daemon (red de seguridad si el Stop
// hook no dispara: terminal muerta en seco, §13.2). Solo corre con sync_auto activo. config lo
// sobreescribe (sync_interval); "0" lo desactiva.
const defaultSyncInterval = 5 * time.Minute

// defaultMaintenanceInterval es cada cuánto el daemon ejecuta el barrido de mantenimiento (checkpoint de WAL
// y purga de mutaciones confirmadas) requerido por la auditoría de durabilidad. config lo
// sobreescribe (maintenance_interval); "0" lo desactiva.
const defaultMaintenanceInterval = 1 * time.Hour

// resolvePort devuelve el puerto efectivo del daemon, resuelto por config (env KANDEL_PORT >
// archivo > default 8765). Único origen de verdad del puerto entre hooks y servidor.
func resolvePort() string {
	return config.Resolve(config.Port)
}

// relevanceThreshold resuelve el umbral de la inyección por relevancia desde config; 0 si no está
// fijado o es inválido (el handler usa entonces su default).
func relevanceThreshold() float64 {
	raw := strings.TrimSpace(config.Resolve(config.RelevanceThreshold))
	if raw == "" {
		return 0
	}
	f, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return 0
	}
	return f
}

// relevanceLimit resuelve el top-K de la inyección por relevancia desde config; 0 si no está fijado
// o es inválido (el handler usa entonces su default).
func relevanceLimit() int {
	raw := strings.TrimSpace(config.Resolve(config.RelevanceLimit))
	if raw == "" {
		return 0
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return 0
	}
	return n
}

// serveCmd arranca la API HTTP local. Expone los casos de uso como endpoints REST para
// integraciones (paneles, scripts) que prefieran HTTP al MCP.
type serveCmd struct{}

func init() { register(serveCmd{}) }

func (serveCmd) Name() string     { return "serve" }
func (serveCmd) Synopsis() string { return "arranca la API HTTP local" }

func (serveCmd) Run(ctx context.Context, args []string, app *App) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(app.Err)
	// Por defecto vacío: si no se pasa --addr, se compone desde KANDEL_PORT en 127.0.0.1.
	addr := fs.String("addr", "", "dirección donde escuchar (por defecto 127.0.0.1:$KANDEL_PORT)")
	syncHub := fs.Bool("sync-hub", false, "arranca el hub de sincronización en vez de la API local")
	mode := fs.String("mode", "", "con --sync-hub: relay (solo en RAM) o backup (en hub.db) (default: sync_hub_mode, backup)")
	tlsCert := fs.String("tls-cert", "", "con --sync-hub: certificado TLS (PEM) para servir HTTPS directo (default: sync_hub_tls_cert)")
	tlsKey := fs.String("tls-key", "", "con --sync-hub: clave privada TLS (PEM) (default: sync_hub_tls_key)")
	fs.Usage = func() {
		fmt.Fprintln(app.Err, "uso: kandel serve [--addr 127.0.0.1:8765]")
		fmt.Fprintln(app.Err, "     kandel serve --sync-hub [--mode relay|backup] [--addr 127.0.0.1:8766] [--tls-cert cert.pem --tls-key key.pem]")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return err
	}
	// Un --mode vacío pero escrito es un valor desconocido, no "usa la configuración".
	modeSet := false
	fs.Visit(func(f *flag.Flag) { modeSet = modeSet || f.Name == "mode" })
	if modeSet && !*syncHub {
		return errors.New("--mode solo vale para el hub: úsalo junto con --sync-hub")
	}
	if *syncHub {
		raw := *mode
		if !modeSet {
			raw = config.Resolve(config.SyncHubMode)
		}
		hubMode, err := config.ParseHubMode(raw)
		if err != nil {
			return err
		}
		return serveHub(ctx, app, hubServeOptions{
			mode:    hubMode,
			addr:    strings.TrimSpace(*addr),
			tlsCert: strings.TrimSpace(*tlsCert),
			tlsKey:  strings.TrimSpace(*tlsKey),
		})
	}
	if strings.TrimSpace(*addr) == "" {
		*addr = "127.0.0.1:" + resolvePort()
	}

	// srv se declara antes de construir el handler para que el disparador de apagado (OnShutdown)
	// pueda cerrarlo de forma ordenada. sync.Once protege contra varias peticiones a /shutdown.
	srv := &nethttp.Server{Addr: *addr}
	var shutdownOnce sync.Once
	srv.Handler = httpadapter.NewHandler(httpadapter.Services{
		Memory:    app.Memory,
		Session:   app.Session,
		Lifecycle: app.Lifecycle,
		Prompt:    app.Prompt,
		Context:   app.Context,
		Project:   app.Project,
		Embedding: app.Embedding,
		Sync:      app.Sync,
		Usage:     app.Usage,
		Review:    app.Review,
		// Línea base de la inyección por relevancia (config del daemon); 0 = default del handler.
		RelevanceThreshold: relevanceThreshold(),
		RelevanceLimit:     relevanceLimit(),
		// OnShutdown apaga el daemon con drenaje acotado. Lo usa `kandel stop` para liberar el
		// binario en ejecución (en Windows el daemon bloquea el .exe e impide actualizarlo).
		OnShutdown: func() {
			shutdownOnce.Do(func() {
				shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				_ = srv.Shutdown(shutdownCtx)
			})
		},
	})

	// Barrido periódico de backfill: reembebe en segundo plano las memorias que se guardaron sin
	// vector (Save es tolerante al embebedor caído). Es la red de seguridad; los hooks disparan
	// además un backfill inmediato. Se omite si el intervalo es 0 o si no hay embebedor cableado.
	if app.Embedding != nil {
		if interval := resolveBackfillInterval(); interval > 0 {
			go runBackfillSweep(ctx, app, interval)
		}
	}

	// Sincronización periódica: red de seguridad si el Stop hook no dispara (terminal muerta en seco).
	// Solo corre si los disparadores automáticos están activos (sync_auto + hub configurado) y el
	// intervalo es > 0. Los caminos manuales (kandel sync) no dependen de esto.
	if app.Sync != nil && config.AutoSyncEnabled() {
		if interval := resolveSyncInterval(); interval > 0 {
			go runSyncSweep(ctx, app, interval)
		}
	}

	// Barrido periódico de mantenimiento de base de datos (truncado de WAL, purga de sync_mutations).
	if interval := resolveMaintenanceInterval(); interval > 0 {
		go runMaintenanceSweep(ctx, app, interval)
	}

	fmt.Fprintf(app.Out, "kandel HTTP escuchando en http://%s\n", *addr)
	// ListenAndServe bloquea hasta que el proceso termina o falla. Un apagado ordenado (vía
	// /shutdown → srv.Shutdown) devuelve ErrServerClosed, que aquí es salida limpia, no error.
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, nethttp.ErrServerClosed) {
		return err
	}
	return nil
}

// hubServeOptions son los ajustes de `serve --sync-hub` que llegan por flag; vacíos caen a config.
type hubServeOptions struct {
	mode    string // ya resuelto y validado
	addr    string
	tlsCert string
	tlsKey  string
}

// hubShutdownGrace es cuánto se espera a que terminen las peticiones en curso al apagar el hub.
const hubShutdownGrace = 10 * time.Second

// serveHub arranca el hub de sincronización (servidor del change-feed) en vez de la API local. Es un
// proceso APARTE del daemon (aunque comparta binario): no corre lógica de dominio, solo guarda filas
// y arbitra por LWW. Escucha en la dirección dada, o en sync_hub_addr (default 127.0.0.1:8766).
//
// En modo backup guarda en hub.db; en modo relay, solo en RAM y sin tocar ese archivo.
//
// Con certificado y clave TLS sirve HTTPS directo (LAN, Tailscale); sin ellos sirve HTTP y debe ir
// detrás de un reverse proxy local que termine el TLS (Caddy). Se apaga de forma ordenada con Ctrl+C o
// SIGTERM (systemd stop): deja terminar las peticiones en curso y cierra la base limpia.
func serveHub(ctx context.Context, app *App, opts hubServeOptions) error {
	relay := opts.mode == config.HubModeRelay
	if !relay && app.OpenHub == nil {
		return errors.New("hub no cableado: esta build no puede hospedar el hub de sync")
	}
	addr := opts.addr
	if addr == "" {
		addr = strings.TrimSpace(config.Resolve(config.SyncHubAddr))
	}
	certFile, keyFile := opts.tlsCert, opts.tlsKey
	if certFile == "" {
		certFile = strings.TrimSpace(config.Resolve(config.SyncHubTLSCert))
	}
	if keyFile == "" {
		keyFile = strings.TrimSpace(config.Resolve(config.SyncHubTLSKey))
	}
	if (certFile == "") != (keyFile == "") {
		return errors.New("TLS del hub incompleto: define el certificado Y la clave (--tls-cert y --tls-key, " +
			"o sync_hub_tls_cert y sync_hub_tls_key), o ninguno de los dos")
	}
	useTLS := certFile != ""
	if !useTLS && !isLoopbackAddr(addr) {
		fmt.Fprintf(app.Err, "⚠️ el hub escucha en %s SIN TLS: el sync_token viajaría en claro. Ponlo detrás de un "+
			"reverse proxy con HTTPS (y escucha en 127.0.0.1) o usa --tls-cert/--tls-key. Los clientes kandel "+
			"rechazan http:// fuera de localhost.\n", addr)
	}

	// Antes de abrir nada: un ajuste de copias inválido no puede pasar en silencio.
	var backups *hubBackups
	if !relay {
		var err error
		if backups, err = configuredHubBackups(app.HubBackup); err != nil {
			return err
		}
	}

	// En relay no se llama a OpenHub: es lo que garantiza que hub.db no se abra ni se cree.
	var store hub.Store
	if relay {
		store = hub.NewMemoryStore()
		fmt.Fprintln(app.Out, "modo relay: las memorias quedan solo en RAM y se pierden al apagar el hub; "+
			"cada PC conserva las suyas")
	} else {
		persistent, closeStore, err := app.OpenHub(ctx)
		if err != nil {
			return fmt.Errorf("abrir el almacén del hub: %w", err)
		}
		defer closeStore()
		store = persistent
		fmt.Fprintln(app.Out, "modo backup: las memorias se guardan en hub.db")
		if backups != nil {
			fmt.Fprintln(app.Out, backups.describe())
		}
	}

	srv := &nethttp.Server{
		Addr:    addr,
		Handler: hub.Handler(store, hubRateLimit(), hub.WithMode(opts.mode)),
		// Timeouts: sin ellos un cliente lento (o malicioso) retiene conexiones para siempre.
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       2 * time.Minute,
		WriteTimeout:      5 * time.Minute,
		IdleTimeout:       2 * time.Minute,
	}

	sigCtx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	if backups != nil && backups.interval > 0 {
		// Registrado después de closeStore, así que espera a la copia antes de que se cierre la base.
		defer backups.start(sigCtx)()
	}
	errCh := make(chan error, 1)
	go func() {
		if useTLS {
			fmt.Fprintf(app.Out, "kandel hub de sync escuchando en https://%s\n", addr)
			errCh <- srv.ListenAndServeTLS(certFile, keyFile)
			return
		}
		fmt.Fprintf(app.Out, "kandel hub de sync escuchando en http://%s\n", addr)
		errCh <- srv.ListenAndServe()
	}()

	select {
	case err := <-errCh:
		if err != nil && !errors.Is(err, nethttp.ErrServerClosed) {
			return err
		}
		return nil
	case <-sigCtx.Done():
		fmt.Fprintln(app.Out, "apagando el hub de sync…")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), hubShutdownGrace)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			return fmt.Errorf("apagar el hub: %w", err)
		}
		return nil
	}
}

// isLoopbackAddr indica si una dirección de escucha host:puerto queda solo en loopback. Un host vacío
// (":8766") escucha en todas las interfaces, así que NO es loopback.
func isLoopbackAddr(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// resolveBackfillInterval devuelve el intervalo del barrido de backfill: KANDEL_BACKFILL_INTERVAL
// (formato de time.ParseDuration, p. ej. "90s", "5m") si está definido, si no el valor por defecto.
// "0" (o cualquier valor <= 0) desactiva el barrido.
func resolveBackfillInterval() time.Duration {
	raw := strings.TrimSpace(config.Resolve(config.BackfillInterval))
	if raw == "" {
		return defaultBackfillInterval
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return defaultBackfillInterval
	}
	return d
}

// runBackfillSweep corre el barrido hasta que el contexto se cancela. Cada tick dispara un
// SweepBackfill (que se omite solo si ya hay uno en curso). Los errores se registran y no detienen
// el barrido: Ollama puede estar caído ahora y volver en el siguiente tick.
func runBackfillSweep(ctx context.Context, app *App, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			res, skipped, err := app.Embedding.SweepBackfill(ctx)
			switch {
			case err != nil:
				log.Printf("barrido de backfill: error tras %d memorias: %v", res.Embedded, err)
			case skipped:
				// ya había uno en curso; nada que registrar.
			case res.Embedded > 0:
				log.Printf("barrido de backfill: %d memoria(s) embebida(s)", res.Embedded)
			}
			if res.Skipped > 0 {
				log.Printf("barrido de backfill: %d memoria(s) saltada(s) por texto no vectorizable (ids: %v)", res.Skipped, res.SkippedIDs)
			}
		}
	}
}

// hubRateLimit devuelve la opción de rate limit del hub según config (sync_hub_rate, peticiones/min por
// IP). Un valor vacío usa el default (120); "0" o negativo desactiva el límite (Handler ignora un
// límite no positivo). La ráfaga se iguala al límite por minuto para tolerar un sync legítimo a golpe.
func hubRateLimit() hub.Option {
	perMin := 120
	if raw := strings.TrimSpace(config.Resolve(config.SyncHubRate)); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil {
			perMin = n
		}
	}
	return hub.WithRateLimit(perMin, perMin)
}

// resolveSyncInterval devuelve el intervalo de la sincronización periódica: KANDEL_SYNC_INTERVAL (formato
// de time.ParseDuration) si está definido, si no el default (5m). "0" (o <= 0) desactiva el timer.
func resolveSyncInterval() time.Duration {
	raw := strings.TrimSpace(config.Resolve(config.SyncInterval))
	if raw == "" {
		return defaultSyncInterval
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return defaultSyncInterval
	}
	return d
}

// runSyncSweep sincroniza cada intervalo hasta que el contexto se cancela: es la red de seguridad si el
// Stop hook no disparó (terminal muerta en seco) y trae lo de las otras máquinas sin esperar a que se
// abra una sesión.
func runSyncSweep(ctx context.Context, app *App, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			syncTick(ctx, app)
		}
	}
}

// syncTick hace una sincronización automática y registra solo lo que cambió algo. Un error no detiene el
// barrido: el hub puede estar apagado ahora y volver en el siguiente intento.
func syncTick(ctx context.Context, app *App) {
	rep, skipped, err := app.Sync.AutoSync(ctx)
	if err != nil {
		log.Printf("sincronización periódica: error: %v", err)
		return
	}
	if skipped {
		return // ya había una en curso
	}
	if rep.FullReason != "" {
		log.Printf("sincronización periódica: %s: %d memoria(s) publicada(s)", rep.FullReason, rep.FullPushed)
	}
	if rep.Pushed > 0 || rep.Pull.Applied > 0 || rep.Pull.Conflicts > 0 {
		log.Printf("sincronización periódica: %d subida(s), %d bajada(s), %d conflicto(s)",
			rep.Pushed, rep.Pull.Applied, rep.Pull.Conflicts)
	}
}

// resolveMaintenanceInterval devuelve el intervalo del barrido de mantenimiento: KANDEL_MAINTENANCE_INTERVAL
// si está definido, si no el default (1h). "0" (o <= 0) desactiva el timer.
func resolveMaintenanceInterval() time.Duration {
	raw := strings.TrimSpace(config.Resolve(config.MaintenanceInterval))
	if raw == "" {
		return defaultMaintenanceInterval
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return defaultMaintenanceInterval
	}
	return d
}

// runMaintenanceSweep corre el barrido de mantenimiento de base de datos hasta que el contexto se
// cancela. Cada tick trunca el WAL y purga las mutaciones sincronizadas. Los errores se registran
// pero no detienen el barrido.
func runMaintenanceSweep(ctx context.Context, app *App, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if app.Maintenance != nil {
				purged, err := app.Maintenance.Sweep(ctx)
				if err != nil {
					log.Printf("barrido de mantenimiento: error: %v", err)
				} else if purged > 0 {
					log.Printf("barrido de mantenimiento: %d mutación(es) sincronizada(s) purgada(s)", purged)
				}
			}
		}
	}
}

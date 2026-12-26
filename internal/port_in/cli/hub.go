package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"path/filepath"
	"time"

	"github.com/javierv-dev/kandel/internal/config"
)

// hubCmd opera sobre la base del hub de esta máquina: `backup` la copia (también con el hub en
// marcha) y `restore` instala una copia (con el hub detenido).
type hubCmd struct{}

func init() { register(hubCmd{}) }

func (hubCmd) Name() string     { return "hub" }
func (hubCmd) Synopsis() string { return "copia o restaura la base del hub (backup|restore)" }

const (
	hubBackupUsage  = "kandel hub backup [destino]"
	hubRestoreUsage = "kandel hub restore <copia>   (con el hub detenido)"
)

func (hubCmd) Run(ctx context.Context, args []string, app *App) error {
	fs := flag.NewFlagSet("hub", flag.ContinueOnError)
	fs.SetOutput(app.Err)
	fs.Usage = func() {
		fmt.Fprintln(app.Err, "uso: "+hubBackupUsage)
		fmt.Fprintln(app.Err, "     "+hubRestoreUsage)
	}
	positionals, err := parseFlags(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if len(positionals) == 0 {
		fs.Usage()
		return errors.New("hub: falta el subcomando (backup o restore)")
	}
	switch sub, rest := positionals[0], positionals[1:]; sub {
	case "backup":
		if len(rest) > 1 {
			fs.Usage()
			return errors.New("hub backup: admite como mucho un destino")
		}
		return runHubBackup(ctx, rest, app)
	case "restore":
		if len(rest) != 1 {
			fs.Usage()
			return errors.New("hub restore: se requiere exactamente una copia")
		}
		return runHubRestore(ctx, rest[0], app)
	default:
		fs.Usage()
		return fmt.Errorf("hub: subcomando desconocido %q (usa backup o restore)", sub)
	}
}

// runHubBackup no limpia copias antiguas: eso lo hace solo el hub tras sus copias automáticas.
func runHubBackup(ctx context.Context, args []string, app *App) error {
	if app.HubBackup == nil {
		return errors.New("hub no cableado: esta build no puede copiar la base del hub")
	}
	var dest string
	if len(args) == 1 {
		var err error
		if dest, err = filepath.Abs(args[0]); err != nil {
			return fmt.Errorf("hub backup: ruta inválida: %w", err)
		}
		if err := app.HubBackup(ctx, dest); err != nil {
			return err
		}
	} else {
		dir, err := config.HubBackupDir()
		if err != nil {
			return err
		}
		if dest, err = writeDatedHubCopy(ctx, dir, time.Now(), app.HubBackup); err != nil {
			return err
		}
	}
	fmt.Fprintf(app.Out, "copia del hub creada en %s\n", dest)
	return nil
}

func runHubRestore(ctx context.Context, src string, app *App) error {
	if app.HubRestore == nil {
		return errors.New("hub no cableado: esta build no puede restaurar la base del hub")
	}
	path, err := filepath.Abs(src)
	if err != nil {
		return fmt.Errorf("hub restore: ruta inválida: %w", err)
	}
	previous, err := app.HubRestore(ctx, path)
	if err != nil {
		return err
	}
	fmt.Fprintf(app.Out, "hub restaurado desde %s\n", path)
	if previous != "" {
		fmt.Fprintf(app.Out, "el hub.db anterior quedó en %s\n", previous)
	}
	fmt.Fprintln(app.Out, "arranca el hub: cada PC volverá a publicar lo que falte en su próxima sincronización.")
	fmt.Fprintln(app.Out, "una memoria borrada en las PC no se recupera así: usa mem_restore.")
	return nil
}

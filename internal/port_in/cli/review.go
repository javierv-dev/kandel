package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"strings"

	"github.com/javierv-dev/kandel/internal/project"
)

// reviewCmd lista las normativas que el repositorio pudo haber dejado atrás. No usa IA.
type reviewCmd struct{}

func init() { register(reviewCmd{}) }

func (reviewCmd) Name() string { return "review" }
func (reviewCmd) Synopsis() string {
	return "lista las normativas que pueden estar desactualizadas frente al repositorio"
}

func (reviewCmd) Run(ctx context.Context, args []string, app *App) error {
	fs := flag.NewFlagSet("review", flag.ContinueOnError)
	fs.SetOutput(app.Err)
	dir := fs.String("dir", ".", "carpeta del repositorio")
	name := fs.String("project", "", "proyecto (por defecto, el de la carpeta)")
	fs.Usage = func() {
		fmt.Fprintln(app.Err, "uso: kandel review [--dir <carpeta>] [--project <nombre>]")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return err
	}
	if app.Review == nil {
		return errors.New("review: la revisión de memorias no está cableada en esta build")
	}
	if *name == "" {
		*name = project.Detect(*dir).Project
	}
	candidates, total, err := app.Review.Scan(ctx, *name, *dir)
	if err != nil {
		return err
	}
	fmt.Fprintf(app.Out, "%s: %d de %d normativas con indicios de estar desactualizadas.\n", *name, len(candidates), total)
	for _, c := range candidates {
		fmt.Fprintf(app.Out, "\n#%d  %s\n", c.Memory.ID, truncateTitle(c.Memory.Title, 90))
		details := make([]string, 0, len(c.Signals))
		for _, s := range c.Signals {
			details = append(details, fmt.Sprintf("%s: %s", s.Kind, s.Detail))
		}
		fmt.Fprintf(app.Out, "    %s\n", strings.Join(details, " · "))
	}
	return nil
}

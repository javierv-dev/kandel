package mcp

import (
	"context"
	"encoding/json"
	"path/filepath"

	"github.com/javierv-dev/kandel/internal/service"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// ReviewPort es la cara de la revisión de memorias contra el repositorio que el MCP consume.
type ReviewPort interface {
	Start(ctx context.Context, project, dir string, force bool) (service.ReviewBatch, error)
	Record(ctx context.Context, project, dir string, results []service.ReviewResult) error
	Awaiting(ctx context.Context, project string) ([]service.AwaitingReview, error)
	Resolve(ctx context.Context, ids []int64) error
}

// reviewSteps viaja en la respuesta de start, y no en el protocolo de inicio, para pagarlo solo cuando
// hay una revisión.
const reviewSteps = `1. Lanza el subagente kandel-revisor en segundo plano con project, dir, branch y memories tal como vienen aquí. Si no existe en este agente, haz tú la comprobación, solo leyendo. Sigue con lo que pidió el usuario.
2. Cuando termine, llama a mem_review action=record con sus veredictos.
3. En una pausa, sin interrumpir, muestra al usuario las propuestas (action=list), hasta 4 por vez, con el motivo y la evidencia. No muestres las vigentes.
4. Aplica SOLO lo que apruebe: corregir → mem_update con el texto nuevo; historia → mem_update type=journal resolution=resolved; caducada → mem_delete (reversible con mem_restore).
5. Cierra cada decisión, también las rechazadas, con action=resolve e ids.`

func registerReviewTools(srv *server.MCPServer, svc Services, allowlist map[string]bool) {
	if svc.Review == nil || !shouldRegister("mem_review", allowlist) {
		return
	}
	srv.AddTool(
		mcp.NewTool("mem_review",
			mcp.WithDescription(`Revisa si las memorias de un proyecto siguen siendo ciertas frente a su repositorio. Úsala cuando kandel lo pida al iniciar la sesión o cuando el usuario diga "revisar memorias".
Acciones: start (reserva la revisión y devuelve las memorias a comprobar y los pasos a seguir), record (guarda los veredictos), list (propuestas que esperan al usuario), resolve (cierra las que ya decidió).
No modifica ninguna memoria: los cambios se aplican aparte y solo con la aprobación del usuario.`),
			mcp.WithTitleAnnotation("Revisar memorias"),
			mcp.WithString("action", mcp.Required(), mcp.Enum("start", "record", "list", "resolve")),
			mcp.WithString("project", mcp.Description("Proyecto (start, record, list)")),
			mcp.WithString("dir", mcp.Description("Ruta absoluta del repositorio (start, record)")),
			mcp.WithBoolean("force", mcp.Description("start: true si la pidió el usuario; omite la espera entre revisiones")),
			mcp.WithArray("results", mcp.Description("record: un veredicto por memoria"), mcp.Items(map[string]any{
				"type":     "object",
				"required": []string{"id", "veredicto", "evidencia", "motivo"},
				"properties": map[string]any{
					"id":              map[string]any{"type": "number"},
					"veredicto":       map[string]any{"type": "string", "enum": []string{"vigente", "corregir", "historia", "caducada", "dudosa"}},
					"evidencia":       map[string]any{"type": "string", "description": "archivo:línea; obligatoria en caducada"},
					"motivo":          map[string]any{"type": "string"},
					"texto_propuesto": map[string]any{"type": "string", "description": "contenido completo nuevo; obligatorio en corregir"},
				},
			})),
			mcp.WithArray("ids", mcp.Description("resolve: memorias ya decididas"), mcp.Items(map[string]any{"type": "number"})),
		),
		handleReview(svc),
	)
}

func handleReview(svc Services) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		action, project, dir := argString(req, "action"), argString(req, "project"), argString(req, "dir")
		if action != "resolve" && project == "" {
			return mcp.NewToolResultError("proyecto ambiguo: pasa 'project'"), nil
		}
		// El proceso MCP no comparte carpeta con la conversación: una ruta relativa apuntaría a otro sitio.
		if (action == "start" || action == "record") && !filepath.IsAbs(dir) {
			return mcp.NewToolResultError("pasa 'dir' con la ruta absoluta del repositorio"), nil
		}
		switch action {
		case "start":
			batch, err := svc.Review.Start(ctx, project, dir, argBool(req, "force", false))
			if err != nil {
				return mcp.NewToolResultError("no se pudo iniciar la revisión: " + err.Error()), nil
			}
			if len(batch.Candidates) == 0 {
				return jsonResult(map[string]any{"memories": []any{}, "message": "no hay memorias que revisar"})
			}
			items := make([]map[string]any, 0, len(batch.Candidates))
			for _, c := range batch.Candidates {
				item := map[string]any{"id": c.Memory.ID, "title": c.Memory.Title, "projects": c.Memory.Project}
				if len(c.Signals) > 0 {
					item["signals"] = c.Signals
				}
				items = append(items, item)
			}
			return jsonResult(map[string]any{"project": project, "dir": batch.Root, "branch": batch.Branch, "memories": items, "steps": reviewSteps})
		case "record":
			results, err := reviewResults(req)
			if err != nil {
				return mcp.NewToolResultError("'results' no tiene el formato esperado: " + err.Error()), nil
			}
			if err := svc.Review.Record(ctx, project, dir, results); err != nil {
				return mcp.NewToolResultError("no se registró ningún veredicto: " + err.Error()), nil
			}
			return reviewList(ctx, svc, project)
		case "list":
			return reviewList(ctx, svc, project)
		case "resolve":
			raw, _ := req.GetArguments()["ids"].([]any)
			ids := make([]int64, 0, len(raw))
			for _, v := range raw {
				if f, ok := v.(float64); ok {
					ids = append(ids, int64(f))
				}
			}
			if err := svc.Review.Resolve(ctx, ids); err != nil {
				return mcp.NewToolResultError("no se cerró ninguna propuesta: " + err.Error()), nil
			}
			return jsonResult(map[string]any{"resolved": ids})
		default:
			return mcp.NewToolResultError("acción desconocida: usa start, record, list o resolve"), nil
		}
	}
}

func reviewResults(req mcp.CallToolRequest) ([]service.ReviewResult, error) {
	raw, err := json.Marshal(req.GetArguments()["results"])
	if err != nil {
		return nil, err
	}
	var out []service.ReviewResult
	err = json.Unmarshal(raw, &out)
	return out, err
}

func reviewList(ctx context.Context, svc Services, project string) (*mcp.CallToolResult, error) {
	awaiting, err := svc.Review.Awaiting(ctx, project)
	if err != nil {
		return mcp.NewToolResultError("error al listar las propuestas: " + err.Error()), nil
	}
	items := make([]map[string]any, 0, len(awaiting))
	for _, a := range awaiting {
		items = append(items, map[string]any{
			"id": a.Memory.ID, "title": a.Memory.Title, "veredicto": a.Review.Verdict,
			"evidencia": a.Review.Evidence, "motivo": a.Review.Reason, "texto_propuesto": a.Review.ProposedText,
		})
	}
	return jsonResult(map[string]any{"awaiting": items})
}

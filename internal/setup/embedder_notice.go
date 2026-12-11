package setup

import (
	"fmt"
	"io"
	"strings"

	"github.com/javierv-dev/kandel/internal/config"
)

// printEmbedderRequirement cierra la salida de install con lo que hace falta para que la búsqueda
// semántica funcione, según el embebedor configurado: con Ollama, que el servidor corra y el
// modelo esté descargado; con un proveedor externo, que la URL, la clave y el modelo estén fijados.
// Lee la config efectiva (entorno > archivo > default), la misma que usará el binario.
func printEmbedderRequirement(out io.Writer) {
	writeEmbedderRequirement(out,
		config.Resolve(config.EmbedProvider),
		config.Resolve(config.EmbedModel),
		config.Resolve(config.EmbedBaseURL),
		config.Resolve(config.EmbedAPIKey))
}

// writeEmbedderRequirement es la parte pura de printEmbedderRequirement, separada para testearla
// sin depender del entorno ni del archivo de config.
func writeEmbedderRequirement(out io.Writer, provider, model, baseURL, apiKey string) {
	if strings.EqualFold(strings.TrimSpace(provider), config.ProviderOpenAI) {
		fmt.Fprintf(out, "Embeddings: proveedor externo compatible con OpenAI (modelo %s).\n", model)
		var missing []string
		if strings.TrimSpace(baseURL) == "" {
			missing = append(missing, "embed_base_url")
		}
		if strings.TrimSpace(apiKey) == "" {
			missing = append(missing, "embed_api_key")
		}
		if len(missing) > 0 {
			fmt.Fprintf(out, "  Falta configurar: %s (kandel config set <clave> <valor>).\n", strings.Join(missing, ", "))
		}
		fmt.Fprintln(out, "  Compruébalo con: kandel doctor")
		return
	}
	fmt.Fprintf(out, "Embeddings: Ollama local con el modelo %s (debe estar corriendo).\n", model)
	fmt.Fprintf(out, "  Si falta el modelo: ollama pull %s\n", model)
	fmt.Fprintln(out, "  Para no usar Ollama, configura un proveedor externo: kandel config set embed_provider openai")
}

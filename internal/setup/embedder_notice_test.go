package setup

import (
	"bytes"
	"strings"
	"testing"
)

func TestEmbedderRequirementOllama(t *testing.T) {
	var buf bytes.Buffer
	writeEmbedderRequirement(&buf, "ollama", "qwen3-embedding:0.6b", "", "")
	got := buf.String()
	if !strings.Contains(got, "Ollama") || !strings.Contains(got, "ollama pull qwen3-embedding:0.6b") {
		t.Errorf("con ollama debe pedir Ollama y el pull del modelo configurado:\n%s", got)
	}
}

func TestEmbedderRequirementOpenAIComplete(t *testing.T) {
	var buf bytes.Buffer
	writeEmbedderRequirement(&buf, "openai", "@cf/qwen/qwen3-embedding-0.6b", "https://x/v1", "clave")
	got := buf.String()
	if strings.Contains(got, "ollama pull") || strings.Contains(got, "Falta") {
		t.Errorf("con un proveedor externo completo no debe mencionar Ollama ni faltantes:\n%s", got)
	}
	if !strings.Contains(got, "@cf/qwen/qwen3-embedding-0.6b") {
		t.Errorf("debe nombrar el modelo configurado:\n%s", got)
	}
	if strings.Contains(got, "clave") {
		t.Errorf("no debe imprimir la clave:\n%s", got)
	}
}

func TestEmbedderRequirementOpenAIMissing(t *testing.T) {
	var buf bytes.Buffer
	writeEmbedderRequirement(&buf, "OpenAI", "m", "", "")
	got := buf.String()
	if !strings.Contains(got, "embed_base_url") || !strings.Contains(got, "embed_api_key") {
		t.Errorf("debe listar las claves que faltan:\n%s", got)
	}
}

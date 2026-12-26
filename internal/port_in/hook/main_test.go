package hook

import (
	"os"
	"testing"
)

// TestMain corta la recursión: si el daemon simulado tarda en responder, el hook lanza su propio
// ejecutable con "serve", que aquí es esta suite. Sin esto se ejecutaría entera otra vez y retendría
// serve.log, y en Windows la prueba original no podría borrar su carpeta temporal.
func TestMain(m *testing.M) {
	if len(os.Args) == 2 && os.Args[1] == "serve" {
		os.Exit(0)
	}
	os.Exit(m.Run())
}

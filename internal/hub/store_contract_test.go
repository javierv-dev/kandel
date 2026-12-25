package hub_test

import (
	"context"
	"encoding/hex"
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/javierv-dev/kandel/internal/adapter/sqlite"
	"github.com/javierv-dev/kandel/internal/hub"
)

// Batería de contrato de hub.Store: los dos modos del hub deben comportarse igual.

var storeFactories = map[string]func(t *testing.T) hub.Store{
	"memory": func(*testing.T) hub.Store { return hub.NewMemoryStore() },
	"sqlite": func(t *testing.T) hub.Store {
		t.Helper()
		store, err := sqlite.OpenHubStore(context.Background(), filepath.Join(t.TempDir(), "hub.db"))
		if err != nil {
			t.Fatalf("OpenHubStore: %v", err)
		}
		t.Cleanup(func() { store.Close() })
		return store
	},
}

var contractAt = time.Date(2026, 7, 7, 10, 0, 0, 0, time.UTC)

func row(key, payload string, at time.Time) hub.Change {
	return hub.Change{Key: key, Op: "upsert", Payload: []byte(payload), UpdatedAt: at, Project: "proj"}
}

func apply(t *testing.T, s hub.Store, token string, changes ...hub.Change) {
	t.Helper()
	if err := s.Apply(context.Background(), "memory", token, changes); err != nil {
		t.Fatalf("Apply: %v", err)
	}
}

func since(t *testing.T, s hub.Store, token string, cursor int64, limit int) hub.Page {
	t.Helper()
	page, err := s.Since(context.Background(), "memory", token, cursor, limit)
	if err != nil {
		t.Fatalf("Since: %v", err)
	}
	return page
}

// assertPage comprueba las filas (como "key=payload", en orden) y los campos de la página.
func assertPage(t *testing.T, page hub.Page, cursor int64, more, reset bool, rows ...string) {
	t.Helper()
	var got []string
	for _, ch := range page.Changes {
		got = append(got, ch.Key+"="+string(ch.Payload))
	}
	if !slices.Equal(got, rows) || page.Cursor != cursor || page.More != more || page.Reset != reset {
		t.Errorf("página: %v cursor=%d more=%v reset=%v; se esperaba %v cursor=%d more=%v reset=%v",
			got, page.Cursor, page.More, page.Reset, rows, cursor, more, reset)
	}
}

func TestContratoStore(t *testing.T) {
	cases := map[string]func(t *testing.T, s hub.Store){
		"orden y bajada incremental": func(t *testing.T, s hub.Store) {
			apply(t, s, "tok", row("b", "1", contractAt), row("a", "2", contractAt))
			assertPage(t, since(t, s, "tok", 0, 0), 2, false, false, "b=1", "a=2")
			assertPage(t, since(t, s, "tok", 2, 0), 2, false, false)
			apply(t, s, "tok", row("c", "3", contractAt))
			assertPage(t, since(t, s, "tok", 2, 0), 3, false, false, "c=3")
			// Reescribir una key la mueve al final.
			apply(t, s, "tok", row("b", "4", contractAt.Add(time.Hour)))
			assertPage(t, since(t, s, "tok", 0, 0), 4, false, false, "a=2", "c=3", "b=4")
		},
		"paginación": func(t *testing.T, s hub.Store) {
			apply(t, s, "tok", row("a", "1", contractAt), row("b", "2", contractAt), row("c", "3", contractAt),
				row("d", "4", contractAt))
			apply(t, s, "tok", row("a", "5", contractAt.Add(time.Hour))) // deja un hueco al principio
			assertPage(t, since(t, s, "tok", 0, 2), 3, true, false, "b=2", "c=3")
			assertPage(t, since(t, s, "tok", 3, 2), 5, false, false, "d=4", "a=5")
			// Una página justa no anuncia más filas; limit <= 0 las sirve todas.
			assertPage(t, since(t, s, "tok", 0, 4), 5, false, false, "b=2", "c=3", "d=4", "a=5")
			assertPage(t, since(t, s, "tok", 0, -1), 5, false, false, "b=2", "c=3", "d=4", "a=5")
		},
		"gana la fecha más reciente": func(t *testing.T, s hub.Store) {
			apply(t, s, "tok", row("k", "v1", contractAt))
			apply(t, s, "tok", row("k", "vieja", contractAt.Add(-time.Nanosecond)))
			apply(t, s, "tok", row("k", "empate", contractAt))
			// El empate se decide por instante, no por zona horaria.
			apply(t, s, "tok", row("k", "empate", contractAt.In(time.FixedZone("x", 3600))))
			assertPage(t, since(t, s, "tok", 0, 0), 1, false, false, "k=v1")
			apply(t, s, "tok", row("k", "v2", contractAt.Add(time.Nanosecond)))
			assertPage(t, since(t, s, "tok", 0, 0), 2, false, false, "k=v2")
		},
		"lote con la key repetida": func(t *testing.T, s hub.Store) {
			apply(t, s, "tok", row("k", "v1", contractAt), row("k", "vieja", contractAt.Add(-time.Hour)),
				row("k", "v2", contractAt.Add(time.Hour)), row("k", "empate", contractAt.Add(time.Hour)))
			assertPage(t, since(t, s, "tok", 0, 0), 2, false, false, "k=v2")
		},
		"tokens y namespaces aislados": func(t *testing.T, s hub.Store) {
			apply(t, s, "tokA", row("k", "A", contractAt))
			assertPage(t, since(t, s, "tokB", 0, 0), 0, false, false)
			apply(t, s, "tokB", row("k", "B", contractAt))
			if err := s.Apply(context.Background(), "skills", "tokA", []hub.Change{row("k", "S", contractAt)}); err != nil {
				t.Fatalf("Apply skills: %v", err)
			}
			assertPage(t, since(t, s, "tokA", 0, 0), 1, false, false, "k=A")
			assertPage(t, since(t, s, "tokB", 0, 0), 1, false, false, "k=B")
			page, err := s.Since(context.Background(), "skills", "tokA", 0, 0)
			if err != nil {
				t.Fatalf("Since skills: %v", err)
			}
			assertPage(t, page, 1, false, false, "k=S")
		},
		"borrados como filas": func(t *testing.T, s hub.Store) {
			apply(t, s, "tok", row("k", "v", contractAt))
			apply(t, s, "tok", hub.Change{Key: "k", Op: "delete", Payload: []byte("{}"),
				UpdatedAt: contractAt.Add(time.Hour), Project: "otro"})
			page := since(t, s, "tok", 0, 0)
			assertPage(t, page, 2, false, false, "k={}")
			if len(page.Changes) != 1 {
				return
			}
			got := page.Changes[0]
			if got.Op != "delete" || got.Project != "otro" || got.UpdatedAt != contractAt.Add(time.Hour) {
				t.Errorf("la fila debía volver completa y en UTC: %+v", got)
			}
		},
		"cursor por delante": func(t *testing.T, s hub.Store) {
			assertPage(t, since(t, s, "tok", 7, 0), 0, false, true) // hub vacío
			apply(t, s, "tok", row("a", "1", contractAt), row("b", "2", contractAt))
			assertPage(t, since(t, s, "tok", 40, 0), 2, false, true, "a=1", "b=2")
			assertPage(t, since(t, s, "tok", 40, 1), 1, true, true, "a=1")
			assertPage(t, since(t, s, "tok", 2, 0), 2, false, false)
		},
		"los payload no se comparten": func(t *testing.T, s hub.Store) {
			sent := row("k", "abc", contractAt)
			apply(t, s, "tok", sent)
			sent.Payload[0] = 'X' // lo entregado
			first := since(t, s, "tok", 0, 0)
			assertPage(t, first, 1, false, false, "k=abc")
			if len(first.Changes) == 1 {
				first.Changes[0].Payload[0] = 'Y' // lo devuelto
			}
			assertPage(t, since(t, s, "tok", 0, 0), 1, false, false, "k=abc")
		},
		"contexto cancelado": func(t *testing.T, s hub.Store) {
			apply(t, s, "tok", row("a", "1", contractAt))
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			err := s.Apply(ctx, "memory", "tok", []hub.Change{row("a", "2", contractAt.Add(time.Hour)), row("b", "3", contractAt)})
			if !errors.Is(err, context.Canceled) {
				t.Errorf("Apply cancelado: %v", err)
			}
			if _, err := s.Since(ctx, "memory", "tok", 0, 0); !errors.Is(err, context.Canceled) {
				t.Errorf("Since cancelado: %v", err)
			}
			assertPage(t, since(t, s, "tok", 0, 0), 1, false, false, "a=1")
		},
		"identificador propio": func(t *testing.T, s hub.Store) {
			if raw, err := hex.DecodeString(s.ID()); err != nil || len(raw) != 16 {
				t.Errorf("se esperaban 128 bits en hexadecimal, fue %q", s.ID())
			}
			id := s.ID()
			apply(t, s, "tok", row("a", "1", contractAt))
			if s.ID() != id {
				t.Errorf("el hub_id no puede cambiar mientras viva el almacén: %q y %q", id, s.ID())
			}
		},
	}
	for storeName, newStore := range storeFactories {
		t.Run(storeName, func(t *testing.T) {
			for name, test := range cases {
				t.Run(name, func(t *testing.T) { test(t, newStore(t)) })
			}
			t.Run("almacenes distintos, ID distintos", func(t *testing.T) {
				if first, second := newStore(t).ID(), newStore(t).ID(); first == second {
					t.Errorf("dos almacenes no pueden compartir hub_id: %q", first)
				}
			})
		})
	}
}

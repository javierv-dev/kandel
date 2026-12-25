package hub_test

import (
	"context"
	"fmt"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/javierv-dev/kandel/internal/hub"
)

// TestMemoryStoreAccesosSimultaneos: varios escritores compiten por las mismas keys mientras un lector
// sigue el cursor. Al final, el almacén y el lector deben tener la versión más reciente de cada una.
func TestMemoryStoreAccesosSimultaneos(t *testing.T) {
	const writers, rounds, sharedKeys = 8, 50, 5
	ctx := context.Background()
	s := hub.NewMemoryStore()

	// La versión más reciente de cada key compartida la escribe siempre el último escritor.
	version := func(writer, round int) int { return round*writers + writer }
	want := map[string]string{}
	for w := range writers {
		for r := range rounds {
			want[fmt.Sprintf("propia-%d-%d", w, r)] = "única"
		}
	}
	for k := range sharedKeys {
		want[fmt.Sprintf("comun-%d", k)] = strconv.Itoa(version(writers-1, rounds-1))
	}

	// follow lee desde cursor hasta el final, aplicando lo leído sobre seen.
	follow := func(cursor int64, seen map[string]string) int64 {
		for {
			page, err := s.Since(ctx, "memory", "tok", cursor, 7)
			if err != nil {
				t.Errorf("Since: %v", err)
				return cursor
			}
			if page.Reset || page.Cursor < cursor {
				t.Errorf("el cursor no puede retroceder: de %d a %d", cursor, page.Cursor)
			}
			for _, ch := range page.Changes {
				seen[ch.Key] = string(ch.Payload)
			}
			cursor = page.Cursor
			if !page.More {
				return cursor
			}
		}
	}

	var wg sync.WaitGroup
	for w := range writers {
		wg.Go(func() {
			for r := range rounds {
				changes := []hub.Change{row(fmt.Sprintf("propia-%d-%d", w, r), "única", contractAt)}
				for k := range sharedKeys {
					changes = append(changes, row(fmt.Sprintf("comun-%d", k), strconv.Itoa(version(w, r)),
						contractAt.Add(time.Duration(version(w, r))*time.Second)))
				}
				if err := s.Apply(ctx, "memory", "tok", changes); err != nil {
					t.Errorf("Apply: %v", err)
				}
			}
		})
	}
	followed := map[string]string{}
	var cursor int64
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		for {
			cursor = follow(cursor, followed)
			select {
			case <-stop:
				return
			default:
			}
		}
	}()
	wg.Wait()
	close(stop)
	<-stopped
	follow(cursor, followed)

	full := map[string]string{}
	follow(0, full)
	for name, got := range map[string]map[string]string{"almacén": full, "lector": followed} {
		if len(got) != len(want) {
			t.Errorf("%s: %d filas, se esperaban %d", name, len(got), len(want))
		}
		for key, payload := range want {
			if got[key] != payload {
				t.Errorf("%s: %s = %q, se esperaba %q", name, key, got[key], payload)
			}
		}
	}
}

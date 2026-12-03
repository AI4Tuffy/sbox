package control

import (
	"fmt"
	"net/http/httptest"
	"path/filepath"
	"sbox/internal/proxy"
	"sbox/internal/runtime"
	"sbox/internal/state"
	"testing"
	"testing/fstest"
)

// Includes Bearer authentication, real SQLite state, all response headers, and a
// recorder that copies every response byte, as a client-facing handler would.
func BenchmarkTaskIndexHTTP(b *testing.B) {
	for _, count := range []int{1, 128} {
		b.Run(fmt.Sprintf("%d-tasks", count), func(b *testing.B) {
			root := b.TempDir()
			db, err := state.Open(filepath.Join(root, "db"))
			if err != nil {
				b.Fatal(err)
			}
			defer db.Close()
			core := New(db, runtime.New(runtime.Config{}), root, "bench-administrator", proxy.Config{})
			defer core.Close()
			for i := 0; i < count; i++ {
				if err := db.Create(state.Task{ID: fmt.Sprint(i), Name: "benchmark task", State: "IDLE", Engine: "pi", Network: "offline", Nodes: []state.Node{{Name: "worker", Level: "L2"}}}); err != nil {
					b.Fatal(err)
				}
			}
			handler := core.HTTP(fstest.MapFS{})
			req := httptest.NewRequest("GET", "/api/v1/tasks", nil)
			req.Header.Set("Authorization", "Bearer bench-administrator")
			b.ReportAllocs()
			for b.Loop() {
				w := httptest.NewRecorder()
				handler.ServeHTTP(w, req)
				if w.Code != 200 || w.Body.Len() < count*100 {
					b.Fatal("incomplete task index")
				}
			}
		})
	}
}

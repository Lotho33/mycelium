package api

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// editorSaveBody builds a JSON editor body whose content is a single repeated
// byte, so a file on disk holding more than one byte can only have come from
// two writers sharing the same temp inode.
func editorSaveBody(w, size int) string {
	return `{"content":"` + strings.Repeat(string(rune('a'+w)), size) + `"}`
}

// Concurrent PUTs on the same path must not corrupt each other: every save
// answers 200 and init.lua ends up holding exactly one writer's content.
func TestFixPutLuaPluginFileConcurrentSavesKeepOneContent(t *testing.T) {
	dir := setupFileEditorPlugin(t, "editor-put-race")
	const writers = 6
	const size = 192 << 10
	const rounds = 12

	for round := 0; round < rounds; round++ {
		var wg sync.WaitGroup
		codes := make([]int, writers)
		for i := 0; i < writers; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				req := httptest.NewRequest(http.MethodPut, "/admin/lua-plugins/file/editor-put-race",
					strings.NewReader(editorSaveBody(i, size)))
				req.SetPathValue("plugin_id", "editor-put-race")
				rec := httptest.NewRecorder()
				putLuaPluginFile(rec, req)
				codes[i] = rec.Code
			}(i)
		}
		wg.Wait()

		for _, code := range codes {
			if code != http.StatusOK {
				t.Fatalf("round %d: concurrent save failed (codes=%v); every save must answer 200", round, codes)
			}
		}

		got, err := os.ReadFile(filepath.Join(dir, "init.lua"))
		if err != nil {
			t.Fatalf("round %d: read init.lua: %v", round, err)
		}
		if len(got) != size {
			t.Fatalf("round %d: init.lua is %d bytes, want %d (codes=%v)", round, len(got), size, codes)
		}
		for _, b := range got {
			if b != got[0] {
				t.Fatalf("round %d: init.lua holds more than one byte, so two saves shared one temp file (codes=%v)", round, codes)
			}
		}

		tmps, err := filepath.Glob(filepath.Join(dir, "*.tmp"))
		if err != nil {
			t.Fatal(err)
		}
		if len(tmps) != 0 {
			t.Fatalf("round %d: temp files left behind: %v", round, tmps)
		}
	}
}

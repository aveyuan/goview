package goview

import (
	"bytes"
	"errors"
	"fmt"
	"html/template"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"
)

var cases = []struct {
	Name string
	Data M
	Out  string
}{
	{
		Name: "echo.tpl",
		Data: M{"name": "GoView"},
		Out:  "$GoView",
	},
	{
		Name: "default.tpl",
		Data: M{"v": nil},
		Out:  "X",
	},
	{
		Name: "dict.tpl",
		Data: M{},
		Out:  "1-2",
	},
	{
		Name: "list.tpl",
		Data: M{},
		Out:  "2",
	},
	{
		Name: "urlquery.tpl",
		Data: M{"q": "a b"},
		Out:  "<a href=\"/search?q=a&#43;b\">search</a>",
	},
	{
		Name: "date.tpl",
		Data: M{"ts": time.Unix(0, 0).UTC()},
		Out:  "1970-01-01",
	},
	{
		Name: "json.tpl",
		Data: M{"v": struct {
			A int `json:"a"`
		}{A: 1}},
		Out: "<script>var x={\"a\":1};</script>",
	},
	{
		Name: "escape.tpl",
		Data: M{"s": "<a>"},
		Out:  "&lt;a&gt;",
	},
	{
		Name: "safehtml.tpl",
		Data: M{"h": "<b>x</b>"},
		Out:  "<b>x</b>",
	},
	{
		Name: "include",
		Data: M{"name": "GoView"},
		Out:  "<v>IncGoView</v>",
	},
	{
		Name: "index",
		Data: M{},
		Out:  "<v>Index</v>",
	},
	{
		Name: "sum",
		Data: M{
			"sum": func(a int, b int) int {
				return a + b
			},
			"a": 1,
			"b": 2,
		},
		Out: "<v>3</v>",
	},
}

func TestViewEngine_RenderWriter(t *testing.T) {
	for _, disableCache := range []bool{true, false} {
		t.Run(fmt.Sprintf("DisableCache=%v", disableCache), func(t *testing.T) {
			gv := New(&Config{
				Root:      "_examples/test",
				Extension: ".tpl",
				Master:    "layouts/master",
				Partials:  []string{},
				Funcs: template.FuncMap{
					"echo": func(v string) string {
						return "$" + v
					},
				},
				DisableCache: disableCache,
			})

			for _, v := range cases {
				buff := new(bytes.Buffer)
				err := gv.RenderWriter(buff, v.Name, v.Data)
				if err != nil {
					t.Errorf("name: %v, data: %v, error: %v", v.Name, v.Data, err)
					continue
				}
				val := strings.TrimSpace(buff.String())
				if val != v.Out {
					t.Errorf("name: %v, actual: %v, expect: %v", v.Name, val, v.Out)
				}
			}
		})
	}
}

func TestViewEngine_RenderWriter_BuiltinFuncOverride(t *testing.T) {
	gvr := New(&Config{
		Root:      "_examples/test",
		Extension: ".tpl",
		Master:    "",
		Partials:  []string{},
		Funcs: template.FuncMap{
			"default": func(d any, v any) any {
				return "OVERRIDE"
			},
		},
		DisableCache: false,
	})

	got, err := gvr.RenderString("override_default.tpl", M{"v": nil})
	if err != nil {
		t.Fatalf("render error: %v", err)
	}
	if strings.TrimSpace(got) != "OVERRIDE" {
		t.Fatalf("actual: %v, expect: %v", got, "OVERRIDE")
	}
}

func TestViewEngine_ConcurrentInclude_NoDataLeak(t *testing.T) {
	gv := New(&Config{
		Root:         "_examples/test",
		Extension:    ".tpl",
		Master:       "layouts/master",
		DisableCache: false,
	})

	const goroutines = 32
	const iterations = 25

	var wg sync.WaitGroup
	errCh := make(chan error, goroutines*iterations)

	for g := range goroutines {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range iterations {
				name := fmt.Sprintf("user-%d-%d", id, i)
				got, err := gv.RenderString("include", M{"name": name})
				if err != nil {
					errCh <- fmt.Errorf("goroutine %d iter %d: %w", id, i, err)
					return
				}
				want := "<v>Inc" + name + "</v>"
				if strings.TrimSpace(got) != want {
					errCh <- fmt.Errorf("data leak detected: got %q, want %q", got, want)
					return
				}
			}
		}(g)
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}

func TestViewEngine_ConcurrentColdCache_Singleflight(t *testing.T) {
	var reads atomic.Int32
	gv := New(&Config{
		Extension:    ".tpl",
		Master:       "",
		DisableCache: false,
	})
	gv.SetFileHandler(func(config Config, tplFile string) (string, error) {
		reads.Add(1)
		time.Sleep(15 * time.Millisecond)
		return "Hello {{.name}}", nil
	})

	const goroutines = 20
	var wg sync.WaitGroup
	errCh := make(chan error, goroutines)

	for i := range goroutines {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			got, err := gv.RenderString("page", M{"name": fmt.Sprintf("%d", id)})
			if err != nil {
				errCh <- err
				return
			}
			want := fmt.Sprintf("Hello %d", id)
			if got != want {
				errCh <- fmt.Errorf("got %q, want %q", got, want)
			}
		}(i)
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	if gotReads := reads.Load(); gotReads != 1 {
		t.Fatalf("expected singleflight to read template once, got %d reads", gotReads)
	}
}

func TestViewEngine_CacheKeyIsolation(t *testing.T) {
	gv := New(&Config{
		Root:         "_examples/test",
		Extension:    ".tpl",
		Master:       "layouts/master",
		DisableCache: false,
	})

	// Render WITHOUT master first.
	noMaster, err := gv.RenderString("index.tpl", M{})
	if err != nil {
		t.Fatalf("render without master failed: %v", err)
	}
	if strings.TrimSpace(noMaster) != "" {
		t.Fatalf("expected empty body for define-only template without master, got %q", noMaster)
	}

	// Now render WITH master; must not collide with the non-master cache entry.
	withMaster, err := gv.RenderString("index", M{})
	if err != nil {
		t.Fatalf("render with master failed: %v", err)
	}
	if strings.TrimSpace(withMaster) != "<v>Index</v>" {
		t.Fatalf("got %q, want %q", withMaster, "<v>Index</v>")
	}
}

func TestViewEngine_EmptyExtensionUsesMaster(t *testing.T) {
	fsys := fstest.MapFS{
		"layouts/master": {Data: []byte("<m>{{template \"content\" .}}</m>")},
		"home":           {Data: []byte("{{define \"content\"}}HOME{{end}}")},
	}
	gv := New(&Config{
		FS:           fsys,
		Extension:    "",
		Master:       "layouts/master",
		DisableCache: false,
	})

	got, err := gv.RenderString("home", nil)
	if err != nil {
		t.Fatalf("render failed: %v", err)
	}
	if got != "<m>HOME</m>" {
		t.Fatalf("got %q, want %q", got, "<m>HOME</m>")
	}
}

func TestViewEngine_RenderErrorDoesNotWritePartialResponse(t *testing.T) {
	fsys := fstest.MapFS{
		"fail.tpl": {Data: []byte("PARTIAL_OUTPUT{{failNow}}")},
	}
	gv := New(&Config{
		FS:        fsys,
		Extension: ".tpl",
		Funcs: template.FuncMap{
			"failNow": func() (string, error) {
				return "", errors.New("boom")
			},
		},
	})

	rec := httptest.NewRecorder()
	err := gv.Render(rec, http.StatusOK, "fail.tpl", nil)
	if err == nil {
		t.Fatal("expected render error, got nil")
	}
	if rec.Body.Len() != 0 {
		t.Fatalf("expected empty body on render error, got %q", rec.Body.String())
	}
	if rec.Flushed {
		t.Fatal("expected response not to be flushed on render error")
	}
}

func TestViewEngine_IncludeCustomDataAndRecursionLimit(t *testing.T) {
	fsys := fstest.MapFS{
		"page.tpl": {Data: []byte(`{{include "part" .Sub}}`)},
		"part.tpl": {Data: []byte(`Sub={{.Val}}`)},
		"a.tpl":    {Data: []byte(`{{include "b"}}`)},
		"b.tpl":    {Data: []byte(`{{include "a"}}`)},
	}
	gv := New(&Config{
		FS:           fsys,
		Extension:    ".tpl",
		DisableCache: false,
	})

	got, err := gv.RenderString("page.tpl", M{"Sub": M{"Val": 42}})
	if err != nil {
		t.Fatalf("include with custom data failed: %v", err)
	}
	if got != "Sub=42" {
		t.Fatalf("got %q, want %q", got, "Sub=42")
	}

	_, err = gv.RenderString("a.tpl", nil)
	if err == nil || !strings.Contains(err.Error(), "recursion depth exceeded") {
		t.Fatalf("expected recursion depth error, got: %v", err)
	}
}

func TestDefaultFileHandler_PathTraversalAndSymlink(t *testing.T) {
	tmpDir := t.TempDir()
	rootDir := filepath.Join(tmpDir, "views")
	if err := os.MkdirAll(rootDir, 0o755); err != nil {
		t.Fatal(err)
	}
	secretFile := filepath.Join(tmpDir, "secret.tpl")
	if err := os.WriteFile(secretFile, []byte("SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rootDir, "ok.tpl"), []byte("OK"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Symlink pointing outside rootDir.
	symlinkPath := filepath.Join(rootDir, "escape.tpl")
	if err := os.Symlink(secretFile, symlinkPath); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}

	gv := New(&Config{
		Root:         rootDir,
		Extension:    ".tpl",
		Master:       "",
		DisableCache: true,
	})

	if got, err := gv.RenderString("ok.tpl", nil); err != nil || got != "OK" {
		t.Fatalf("expected ok.tpl to render OK, got %q, err=%v", got, err)
	}

	for _, bad := range []string{"../secret.tpl", "/etc/passwd", "escape.tpl", ""} {
		if _, err := gv.RenderString(bad, nil); err == nil {
			t.Errorf("expected error for dangerous template name %q, got nil", bad)
		}
	}
}

func TestViewEngine_FSFileHandler(t *testing.T) {
	fsys := fstest.MapFS{
		"templates/layouts/master.html": {Data: []byte("<div>{{template \"content\" .}}</div>")},
		"templates/index.html":          {Data: []byte("{{define \"content\"}}Hello {{.Name}}{{end}}")},
	}

	gv := New(&Config{
		Root:         "templates",
		Extension:    ".html",
		Master:       "layouts/master",
		FS:           fsys,
		DisableCache: false,
	})

	got, err := gv.RenderString("index", M{"Name": "FS"})
	if err != nil {
		t.Fatalf("FS render failed: %v", err)
	}
	if got != "<div>Hello FS</div>" {
		t.Fatalf("got %q, want %q", got, "<div>Hello FS</div>")
	}

	if _, err := gv.RenderString("../secret", nil); err == nil {
		t.Fatal("expected error for traversal path in FSFileHandler")
	}
}

func TestViewEngine_DisableCacheAndClearCache(t *testing.T) {
	var version atomic.Int32
	version.Store(1)

	gv := New(&Config{
		Extension:    ".tpl",
		DisableCache: true,
	})
	gv.SetFileHandler(func(config Config, tplFile string) (string, error) {
		return fmt.Sprintf("v%d", version.Load()), nil
	})

	// With DisableCache=true, tplMap must remain empty.
	if got, err := gv.RenderString("t.tpl", nil); err != nil || got != "v1" {
		t.Fatalf("got %q, err=%v", got, err)
	}
	gv.tplMutex.RLock()
	cacheLen := len(gv.tplMap)
	gv.tplMutex.RUnlock()
	if cacheLen != 0 {
		t.Fatalf("expected empty tplMap when DisableCache=true, got %d", cacheLen)
	}

	// Enable cache and render v2.
	gv.SetDisableCache(false)
	version.Store(2)
	if got, err := gv.RenderString("t.tpl", nil); err != nil || got != "v2" {
		t.Fatalf("got %q, err=%v", got, err)
	}

	// Still cached at v2 even when source changes to v3.
	version.Store(3)
	if got, err := gv.RenderString("t.tpl", nil); err != nil || got != "v2" {
		t.Fatalf("expected cached v2, got %q, err=%v", got, err)
	}

	// ClearCache forces reload of v3.
	gv.ClearCache()
	if got, err := gv.RenderString("t.tpl", nil); err != nil || got != "v3" {
		t.Fatalf("expected reloaded v3 after ClearCache, got %q, err=%v", got, err)
	}
}

func TestViewEngine_ConfigDefensiveCopy(t *testing.T) {
	cfg := &Config{
		FS: fstest.MapFS{
			"a.tpl": {Data: []byte("{{fn}}")},
		},
		Extension: ".tpl",
		Funcs: template.FuncMap{
			"fn": func() string { return "original" },
		},
	}
	gv := New(cfg)

	// Mutate caller's Config after New(); engine must be unaffected.
	cfg.Funcs["fn"] = func() string { return "mutated" }

	got, err := gv.RenderString("a.tpl", nil)
	if err != nil {
		t.Fatalf("render failed: %v", err)
	}
	if got != "original" {
		t.Fatalf("got %q, want %q", got, "original")
	}
}

func TestBuiltinFuncs_NilHandling(t *testing.T) {
	fsys := fstest.MapFS{
		"nil.tpl": {Data: []byte(`[{{$q := urlquery .A}}{{$q}}][{{escape .A}}][{{safeHTML .A}}][{{default "fallback" .A}}]`)},
	}
	gv := New(&Config{
		FS:        fsys,
		Extension: ".tpl",
	})
	got, err := gv.RenderString("nil.tpl", M{"A": nil})
	if err != nil {
		t.Fatalf("render failed: %v", err)
	}
	if got != "[][][][fallback]" {
		t.Fatalf("got %q, want %q", got, "[][][][fallback]")
	}
}

func TestViewEngine_IncludeWithExtension(t *testing.T) {
	fsys := fstest.MapFS{
		"page.tpl": {Data: []byte(`{{include "part.tpl"}}`)},
		"part.tpl": {Data: []byte(`Part:{{.Name}}`)},
	}
	gv := New(&Config{
		FS:           fsys,
		Extension:    ".tpl",
		DisableCache: false,
	})

	got, err := gv.RenderString("page.tpl", M{"Name": "OK"})
	if err != nil {
		t.Fatalf("render failed: %v", err)
	}
	if got != "Part:OK" {
		t.Fatalf("got %q, want %q", got, "Part:OK")
	}
}

func TestViewEngine_SingleflightPanicDoesNotDeadlock(t *testing.T) {
	var calls atomic.Int32
	gv := New(&Config{
		Extension:    ".tpl",
		DisableCache: false,
	})
	gv.SetFileHandler(func(config Config, tplFile string) (string, error) {
		if calls.Add(1) == 1 {
			panic("simulated handler panic")
		}
		return "RECOVERED", nil
	})

	func() {
		defer func() { _ = recover() }()
		_, _ = gv.RenderString("p.tpl", nil)
	}()

	// Subsequent call must not deadlock and should succeed.
	got, err := gv.RenderString("p.tpl", nil)
	if err != nil || got != "RECOVERED" {
		t.Fatalf("got %q, err=%v; want RECOVERED, nil", got, err)
	}
}

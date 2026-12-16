package ginview

import (
	"errors"
	"html/template"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/aveyuan/goview"
	"github.com/gin-gonic/gin"
)

func TestGinView_RenderSuccess(t *testing.T) {
	gin.SetMode(gin.TestMode)

	fsys := fstest.MapFS{
		"layouts/master.html": {Data: []byte("<m>{{template \"content\" .}}</m>")},
		"index.html":          {Data: []byte("{{define \"content\"}}Hi {{.Name}}{{end}}")},
	}

	router := gin.New()
	router.HTMLRender = New(&goview.Config{
		FS:        fsys,
		Extension: ".html",
		Master:    "layouts/master",
	})

	router.GET("/", func(c *gin.Context) {
		c.HTML(http.StatusOK, "index", gin.H{"Name": "Gin"})
	})

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
	}
	if got := rec.Body.String(); got != "<m>Hi Gin</m>" {
		t.Fatalf("body = %q, want %q", got, "<m>Hi Gin</m>")
	}
	if ct := rec.Header().Get("Content-Type"); ct != "text/html; charset=utf-8" {
		t.Fatalf("Content-Type = %q, want text/html; charset=utf-8", ct)
	}
}

func TestGinView_Middleware(t *testing.T) {
	gin.SetMode(gin.TestMode)

	fsys := fstest.MapFS{
		"page.html": {Data: []byte("Page:{{.Title}}")},
	}

	router := gin.New()
	router.Use(NewMiddleware(&goview.Config{
		FS:        fsys,
		Extension: ".html",
	}))
	router.GET("/page", func(c *gin.Context) {
		HTML(c, http.StatusOK, "page.html", gin.H{"Title": "OK"})
	})

	req := httptest.NewRequest(http.MethodGet, "/page", nil)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
	}
	if got := rec.Body.String(); got != "Page:OK" {
		t.Fatalf("body = %q, want %q", got, "Page:OK")
	}
}

func TestGinView_RenderError_ReleaseVsDebug(t *testing.T) {
	fsys := fstest.MapFS{
		"broken.html": {Data: []byte("PARTIAL{{boom}}")},
	}

	newEngine := func() *ViewEngine {
		return New(&goview.Config{
			FS:        fsys,
			Extension: ".html",
			Funcs: template.FuncMap{
				"boom": func() (string, error) {
					return "", errors.New("secret-internal-path-error")
				},
			},
		})
	}

	t.Run("DebugMode", func(t *testing.T) {
		gin.SetMode(gin.DebugMode)
		t.Cleanup(func() { gin.SetMode(gin.TestMode) })

		router := gin.New()
		router.HTMLRender = newEngine()
		router.GET("/err", func(c *gin.Context) {
			c.HTML(http.StatusOK, "broken.html", nil)
		})

		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/err", nil))

		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want %d", rec.Code, http.StatusInternalServerError)
		}
		body := rec.Body.String()
		if strings.Contains(body, "PARTIAL") {
			t.Fatalf("expected no partial HTML output on error, got %q", body)
		}
		if !strings.Contains(body, "secret-internal-path-error") {
			t.Fatalf("expected error detail in debug mode, got %q", body)
		}
	})

	t.Run("ReleaseMode", func(t *testing.T) {
		gin.SetMode(gin.ReleaseMode)
		t.Cleanup(func() { gin.SetMode(gin.TestMode) })

		router := gin.New()
		router.HTMLRender = newEngine()
		router.GET("/err", func(c *gin.Context) {
			c.HTML(http.StatusOK, "broken.html", nil)
		})

		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/err", nil))

		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want %d", rec.Code, http.StatusInternalServerError)
		}
		body := rec.Body.String()
		if strings.Contains(body, "PARTIAL") {
			t.Fatalf("expected no partial HTML output on error, got %q", body)
		}
		if !strings.Contains(body, "secret-internal-path-error") {
			t.Fatalf("expected error detail in release mode as well, got %q", body)
		}
		if !strings.Contains(body, "Render Error") {
			t.Fatalf("expected Render Error page in release mode, got %q", body)
		}
	})
}

func TestGinView_PreservesCustomContentType(t *testing.T) {
	gin.SetMode(gin.TestMode)

	fsys := fstest.MapFS{
		"xml.tpl": {Data: []byte("<root/>")},
	}

	router := gin.New()
	router.HTMLRender = New(&goview.Config{
		FS:        fsys,
		Extension: ".tpl",
	})
	router.GET("/xml", func(c *gin.Context) {
		c.Header("Content-Type", "application/xml; charset=utf-8")
		c.HTML(http.StatusOK, "xml.tpl", nil)
	})

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/xml", nil))

	if ct := rec.Header().Get("Content-Type"); ct != "application/xml; charset=utf-8" {
		t.Fatalf("Content-Type = %q, want application/xml; charset=utf-8", ct)
	}
}

package goview

import (
	"bytes"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"text/template/parse"
)

const (
	defaultMaxIncludeDepth = 32
	maxPooledBufferCap     = 64 * 1024
)

// HTMLContentType default HTML Content-Type header value.
var HTMLContentType = []string{"text/html; charset=utf-8"}

// DefaultConfig default config
var DefaultConfig = &Config{
	Root:         "views",
	Extension:    ".html",
	Master:       "layouts/master",
	Partials:     []string{},
	Funcs:        make(template.FuncMap),
	DisableCache: false,
	Delims:       Delims{Left: "{{", Right: "}}"},
}

var bufferPool = sync.Pool{
	New: func() any {
		return new(bytes.Buffer)
	},
}

func getBuffer() *bytes.Buffer {
	buf := bufferPool.Get().(*bytes.Buffer)
	buf.Reset()
	return buf
}

func putBuffer(buf *bytes.Buffer) {
	if buf.Cap() > maxPooledBufferCap {
		return
	}
	buf.Reset()
	bufferPool.Put(buf)
}

type cacheKey struct {
	name      string
	useMaster bool
}

type cachedTemplate struct {
	tpl         *template.Template
	usesInclude bool
}

type compileCall struct {
	done chan struct{}
	ct   *cachedTemplate
	err  error
}

// ViewEngine view template engine
type ViewEngine struct {
	config           Config
	baseFuncs        template.FuncMap
	hasCustomInclude bool
	tplMap           map[cacheKey]*cachedTemplate
	tplMutex         sync.RWMutex
	inflight         map[cacheKey]*compileCall
	inflightMu       sync.Mutex
	cacheEpoch       atomic.Uint64
	fileHandler      atomic.Pointer[FileHandler]
	disableCache     atomic.Bool
}

// Config configuration options
type Config struct {
	Root         string           // view root
	Extension    string           // template extension
	Master       string           // template master
	Partials     []string         // template partial, such as head, foot
	Funcs        template.FuncMap // template functions
	DisableCache bool             // disable cache, debug mode
	Delims       Delims           // delimiters
	FS           fs.FS            // optional fs.FS (e.g. embed.FS) to load templates from
}

// M map interface for data
type M map[string]any

// Delims delims for template
type Delims struct {
	Left  string
	Right string
}

// FileHandler file handler interface
type FileHandler func(config Config, tplFile string) (content string, err error)

// New new template engine
func New(config *Config) *ViewEngine {
	if config == nil {
		config = DefaultConfig
	}

	// Defensively copy config to prevent external mutations / data races.
	cfg := *config
	cfg.Partials = slices.Clone(config.Partials)
	if config.Funcs != nil {
		cfg.Funcs = maps.Clone(config.Funcs)
	} else {
		cfg.Funcs = make(template.FuncMap)
	}

	// Pre-merge builtin functions and user-defined functions once.
	baseFuncs := builtinFuncMap()
	_, hasCustomInclude := cfg.Funcs["include"]
	if !hasCustomInclude {
		baseFuncs["include"] = func(layout string, customData ...any) (template.HTML, error) {
			return "", fmt.Errorf("ViewEngine include function not bound")
		}
	}
	for k, v := range cfg.Funcs {
		baseFuncs[k] = v
	}

	e := &ViewEngine{
		config:           cfg,
		baseFuncs:        baseFuncs,
		hasCustomInclude: hasCustomInclude,
		tplMap:           make(map[cacheKey]*cachedTemplate),
		inflight:         make(map[cacheKey]*compileCall),
	}

	var handler FileHandler
	if cfg.FS != nil {
		handler = FSFileHandler(cfg.FS)
	} else {
		handler = DefaultFileHandler()
	}
	e.fileHandler.Store(&handler)
	e.disableCache.Store(cfg.DisableCache)
	return e
}

// SetDisableCache updates DisableCache flag safely at runtime.
func (e *ViewEngine) SetDisableCache(disable bool) {
	e.disableCache.Store(disable)
}

// DisableCache returns current DisableCache flag.
func (e *ViewEngine) DisableCache() bool {
	return e.disableCache.Load()
}

// ClearCache removes all cached templates safely at runtime.
func (e *ViewEngine) ClearCache() {
	e.tplMutex.Lock()
	e.cacheEpoch.Add(1)
	clear(e.tplMap)
	e.tplMutex.Unlock()
}

// Default new default template engine
func Default() *ViewEngine {
	return New(DefaultConfig)
}

// Render render template with http.ResponseWriter.
// Renders into a pooled buffer first so errors do not send partial HTML or a premature status code.
func (e *ViewEngine) Render(w http.ResponseWriter, statusCode int, name string, data any) error {
	buf := getBuffer()
	defer putBuffer(buf)

	if err := e.executeRender(buf, name, data); err != nil {
		return err
	}

	header := w.Header()
	if val := header["Content-Type"]; len(val) == 0 {
		header["Content-Type"] = HTMLContentType
	}
	w.WriteHeader(statusCode)
	_, err := buf.WriteTo(w)
	return err
}

// RenderWriter render template with io.Writer
func (e *ViewEngine) RenderWriter(w io.Writer, name string, data any) error {
	return e.executeRender(w, name, data)
}

// RenderString render template and return the rendered HTML string.
func (e *ViewEngine) RenderString(name string, data any) (string, error) {
	buf := getBuffer()
	defer putBuffer(buf)

	if err := e.executeRender(buf, name, data); err != nil {
		return "", err
	}
	return buf.String(), nil
}

func (e *ViewEngine) executeRender(out io.Writer, name string, data any) error {
	useMaster := true
	if e.config.Extension != "" && filepath.Ext(name) == e.config.Extension {
		useMaster = false
		name = strings.TrimSuffix(name, e.config.Extension)
	}
	return e.executeTemplate(out, name, data, useMaster, 0)
}

func (e *ViewEngine) executeTemplate(out io.Writer, name string, data any, useMaster bool, depth int) error {
	if depth > defaultMaxIncludeDepth {
		return fmt.Errorf("ViewEngine include recursion depth exceeded (%d) for template %q", defaultMaxIncludeDepth, name)
	}

	ct, err := e.loadTemplate(name, useMaster)
	if err != nil {
		return err
	}

	exeName := name
	if useMaster && e.config.Master != "" {
		exeName = e.config.Master
	}

	execTpl := ct.tpl
	if ct.usesInclude && !e.hasCustomInclude {
		// Clone the unexecuted cached template so per-request include closure never mutates shared state.
		execTpl, err = ct.tpl.Clone()
		if err != nil {
			return fmt.Errorf("ViewEngine clone template %q error: %w", name, err)
		}
		execTpl.Funcs(template.FuncMap{
			"include": func(layout string, customData ...any) (template.HTML, error) {
				includeData := data
				if len(customData) == 1 {
					includeData = customData[0]
				} else if len(customData) > 1 {
					return "", fmt.Errorf("include expects 1 or 2 arguments, got %d", len(customData)+1)
				}
				if e.config.Extension != "" && filepath.Ext(layout) == e.config.Extension {
					layout = strings.TrimSuffix(layout, e.config.Extension)
				}
				buf := getBuffer()
				defer putBuffer(buf)
				if err := e.executeTemplate(buf, layout, includeData, false, depth+1); err != nil {
					return "", err
				}
				return template.HTML(buf.String()), nil
			},
		})
	}

	if err := execTpl.ExecuteTemplate(out, exeName, data); err != nil {
		return fmt.Errorf("ViewEngine execute template error: %w", err)
	}
	return nil
}

func (e *ViewEngine) loadTemplate(name string, useMaster bool) (*cachedTemplate, error) {
	if e.DisableCache() {
		return e.compileTemplate(name, useMaster)
	}

	key := cacheKey{name: name, useMaster: useMaster}

	e.tplMutex.RLock()
	ct, ok := e.tplMap[key]
	e.tplMutex.RUnlock()
	if ok {
		return ct, nil
	}

	// Deduplicate concurrent compilations for the same template key.
	e.inflightMu.Lock()
	// Re-check cache in case a previous compile finished just before we acquired inflightMu.
	e.tplMutex.RLock()
	ct, ok = e.tplMap[key]
	e.tplMutex.RUnlock()
	if ok {
		e.inflightMu.Unlock()
		return ct, nil
	}

	if call, exists := e.inflight[key]; exists {
		e.inflightMu.Unlock()
		<-call.done
		return call.ct, call.err
	}

	call := &compileCall{done: make(chan struct{})}
	e.inflight[key] = call
	epoch := e.cacheEpoch.Load()
	e.inflightMu.Unlock()

	var err error
	completed := false
	defer func() {
		if !completed {
			call.err = fmt.Errorf("ViewEngine compile template %q panicked", name)
		} else {
			call.ct = ct
			call.err = err
		}
		e.inflightMu.Lock()
		delete(e.inflight, key)
		e.inflightMu.Unlock()
		close(call.done)
	}()

	ct, err = e.compileTemplate(name, useMaster)
	completed = true
	if err == nil && !e.DisableCache() {
		e.tplMutex.Lock()
		if e.cacheEpoch.Load() == epoch {
			e.tplMap[key] = ct
		}
		e.tplMutex.Unlock()
	}

	return ct, err
}

func (e *ViewEngine) compileTemplate(name string, useMaster bool) (*cachedTemplate, error) {
	tplList := make([]string, 0, len(e.config.Partials)+2)
	if useMaster && e.config.Master != "" {
		tplList = append(tplList, e.config.Master)
	}
	tplList = append(tplList, name)
	tplList = append(tplList, e.config.Partials...)

	handler := *e.fileHandler.Load()
	tpl := template.New(name).Funcs(e.baseFuncs).Delims(e.config.Delims.Left, e.config.Delims.Right)

	for _, v := range tplList {
		content, err := handler(e.config, v)
		if err != nil {
			return nil, err
		}
		var tmpl *template.Template
		if v == name {
			tmpl = tpl
		} else {
			tmpl = tpl.New(v)
		}
		if _, err := tmpl.Parse(content); err != nil {
			return nil, fmt.Errorf("ViewEngine render parser name:%v, error: %w", v, err)
		}
	}

	usesInclude := false
	if !e.hasCustomInclude {
		usesInclude = templateUsesIdent(tpl, "include")
	}

	return &cachedTemplate{
		tpl:         tpl,
		usesInclude: usesInclude,
	}, nil
}

func templateUsesIdent(tpl *template.Template, ident string) bool {
	for _, t := range tpl.Templates() {
		if t.Tree != nil && t.Tree.Root != nil && nodeUsesIdent(t.Tree.Root, ident) {
			return true
		}
	}
	return false
}

func nodeUsesIdent(n parse.Node, ident string) bool {
	if n == nil {
		return false
	}
	switch node := n.(type) {
	case *parse.ListNode:
		if node == nil {
			return false
		}
		for _, child := range node.Nodes {
			if nodeUsesIdent(child, ident) {
				return true
			}
		}
	case *parse.ActionNode:
		return nodeUsesIdent(node.Pipe, ident)
	case *parse.PipeNode:
		if node == nil {
			return false
		}
		for _, cmd := range node.Cmds {
			if nodeUsesIdent(cmd, ident) {
				return true
			}
		}
	case *parse.CommandNode:
		for _, arg := range node.Args {
			if nodeUsesIdent(arg, ident) {
				return true
			}
		}
	case *parse.IdentifierNode:
		return node.Ident == ident
	case *parse.IfNode:
		return nodeUsesIdent(node.Pipe, ident) || nodeUsesIdent(node.List, ident) || nodeUsesIdent(node.ElseList, ident)
	case *parse.RangeNode:
		return nodeUsesIdent(node.Pipe, ident) || nodeUsesIdent(node.List, ident) || nodeUsesIdent(node.ElseList, ident)
	case *parse.WithNode:
		return nodeUsesIdent(node.Pipe, ident) || nodeUsesIdent(node.List, ident) || nodeUsesIdent(node.ElseList, ident)
	case *parse.TemplateNode:
		return nodeUsesIdent(node.Pipe, ident)
	case *parse.ChainNode:
		return nodeUsesIdent(node.Node, ident)
	}
	return false
}

// SetFileHandler set file handler safely at runtime.
func (e *ViewEngine) SetFileHandler(handle FileHandler) {
	if handle == nil {
		panic("FileHandler can't set nil!")
	}
	e.fileHandler.Store(&handle)
}

// DefaultFileHandler new default file handler backed by os.Root for traversal-safe and symlink-safe reads.
func DefaultFileHandler() FileHandler {
	return func(config Config, tplFile string) (content string, err error) {
		if tplFile == "" {
			return "", fmt.Errorf("ViewEngine render read name:%v, error: empty template name", tplFile)
		}

		rootDir := config.Root
		if rootDir == "" {
			rootDir = "."
		}

		root, err := os.OpenRoot(rootDir)
		if err != nil {
			return "", fmt.Errorf("ViewEngine render read name:%v, root:%v, error: %w", tplFile, rootDir, err)
		}
		defer root.Close()

		rel := filepath.Clean(tplFile + config.Extension)
		f, err := root.Open(rel)
		if err != nil {
			return "", fmt.Errorf("ViewEngine render read name:%v, path:%v, error: %w", tplFile, filepath.Join(rootDir, rel), err)
		}
		defer f.Close()

		data, err := io.ReadAll(f)
		if err != nil {
			return "", fmt.Errorf("ViewEngine render read name:%v, path:%v, error: %w", tplFile, filepath.Join(rootDir, rel), err)
		}
		return string(data), nil
	}
}

// FSFileHandler returns a FileHandler that reads templates from an io/fs.FS (such as embed.FS).
func FSFileHandler(fsys fs.FS) FileHandler {
	if fsys == nil {
		panic("FSFileHandler fsys can't be nil!")
	}
	return func(config Config, tplFile string) (content string, err error) {
		if tplFile == "" {
			return "", fmt.Errorf("ViewEngine render read name:%v, error: empty template name", tplFile)
		}

		rel := path.Clean(strings.ReplaceAll(tplFile+config.Extension, "\\", "/"))
		if strings.HasPrefix(rel, "/") || strings.HasPrefix(rel, "../") || rel == ".." {
			return "", fmt.Errorf("ViewEngine render read name:%v, error: invalid template path", tplFile)
		}

		fullPath := rel
		if config.Root != "" && config.Root != "." {
			rootClean := strings.TrimPrefix(path.Clean(strings.ReplaceAll(config.Root, "\\", "/")), "/")
			if rootClean != "" && rootClean != "." {
				fullPath = path.Join(rootClean, rel)
			}
		}

		if !fs.ValidPath(fullPath) {
			return "", fmt.Errorf("ViewEngine render read name:%v, path:%v, error: invalid template path", tplFile, fullPath)
		}

		data, err := fs.ReadFile(fsys, fullPath)
		if err != nil {
			return "", fmt.Errorf("ViewEngine render read name:%v, path:%v, error: %w", tplFile, fullPath, err)
		}
		return string(data), nil
	}
}

package goview

import (
	"net/http"
	"sync/atomic"
)

var instance atomic.Pointer[ViewEngine]

// Use sets the default ViewEngine instance.
// Passing nil resets the default instance to Default().
func Use(engine *ViewEngine) {
	if engine == nil {
		engine = Default()
	}
	instance.Store(engine)
}

func defaultInstance() *ViewEngine {
	if inst := instance.Load(); inst != nil {
		return inst
	}
	def := Default()
	if instance.CompareAndSwap(nil, def) {
		return def
	}
	return instance.Load()
}

// Render renders a view template using the default instance.
func Render(w http.ResponseWriter, status int, name string, data any) error {
	return defaultInstance().Render(w, status, name, data)
}

// Package goview is a lightweight, minimalist and idiomatic template library
// based on Go's html/template for building Go web applications.
//
// Example:
//
//	package main
//
//	import (
//		"fmt"
//		"net/http"
//
//		"github.com/aveyuan/goview"
//	)
//
//	func main() {
//		// Render index using "index" without ".html" extension to render with master layout.
//		http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
//			err := goview.Render(w, http.StatusOK, "index", goview.M{
//				"title": "Index title!",
//				"add": func(a int, b int) int {
//					return a + b
//				},
//			})
//			if err != nil {
//				http.Error(w, fmt.Sprintf("Render index error: %v", err), http.StatusInternalServerError)
//			}
//		})
//
//		// Render page using "page.html" with ".html" extension to render without master layout.
//		http.HandleFunc("/page", func(w http.ResponseWriter, r *http.Request) {
//			err := goview.Render(w, http.StatusOK, "page.html", goview.M{"title": "Page file title!!"})
//			if err != nil {
//				http.Error(w, fmt.Sprintf("Render page.html error: %v", err), http.StatusInternalServerError)
//			}
//		})
//
//		fmt.Println("Listening and serving HTTP on :9090")
//		_ = http.ListenAndServe(":9090", nil)
//	}
//
// Learn more at https://github.com/aveyuan/goview
//
// Supports:
//   - ginview for Gin framework: https://pkg.go.dev/github.com/aveyuan/goview/supports/ginview
package goview

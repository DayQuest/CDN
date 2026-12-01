package main

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gorilla/mux"
)

func TestCorsMiddlewareHandlesOptionsPreflightOnGetOnlyRoute(t *testing.T) {
	router := mux.NewRouter()
	called := false
	router.HandleFunc("/video/{video}", func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusOK)
	}).Methods("GET")

	handler := corsMiddleware(router)

	req := httptest.NewRequest(http.MethodOptions, "/video/sample.mp4", nil)
	req.Header.Set("Origin", "http://192.168.178.135:8091")
	req.Header.Set("Access-Control-Request-Method", "GET")
	req.Header.Set("Access-Control-Request-Headers", "Range")
	rec := httptest.NewRecorder()

	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("expected 204 No Content for OPTIONS preflight, got %d", rec.Code)
	}
	if called {
		t.Fatalf("expected GET handler not to be invoked on OPTIONS preflight")
	}
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "*" {
		t.Fatalf("expected Access-Control-Allow-Origin '*', got %q", got)
	}
	if got := rec.Header().Get("Access-Control-Allow-Headers"); got != "Content-Type, Authorization, Range" {
		t.Fatalf("expected Range in Access-Control-Allow-Headers, got %q", got)
	}
	if got := rec.Header().Get("Access-Control-Expose-Headers"); got != "Content-Range, Accept-Ranges, Content-Length" {
		t.Fatalf("expected byte-range headers in Access-Control-Expose-Headers, got %q", got)
	}
}

func TestCorsMiddlewarePassesThroughGetRequestsWithHeaders(t *testing.T) {
	router := mux.NewRouter()
	called := false
	router.HandleFunc("/video/{video}", func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusPartialContent)
	}).Methods("GET")

	handler := corsMiddleware(router)

	req := httptest.NewRequest(http.MethodGet, "/video/sample.mp4", nil)
	req.Header.Set("Range", "bytes=0-1023")
	rec := httptest.NewRecorder()

	handler.ServeHTTP(rec, req)

	if !called {
		t.Fatalf("expected GET handler to be invoked")
	}
	if rec.Code != http.StatusPartialContent {
		t.Fatalf("expected 206 Partial Content, got %d", rec.Code)
	}
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "*" {
		t.Fatalf("expected Access-Control-Allow-Origin '*', got %q", got)
	}
}

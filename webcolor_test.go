package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func get(handler http.HandlerFunc) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	handler(w, httptest.NewRequest("GET", "/", nil))
	return w
}

func TestLimit(t *testing.T) {
	duration, interval = 300*time.Millisecond, 50*time.Millisecond
	serving, queue = make(chan struct{}, 1), make(chan struct{}, 1)
	completed, rejected = 0, 0
	if code := get(readyz).Code; code != 200 {
		t.Errorf("idle: /readyz returned %d", code)
	}
	// One request gets served, one gets queued, one gets rejected.
	codes := make(chan int, 3)
	for i := 0; i < 3; i++ {
		go func() { codes <- get(defaultHandler).Code }()
	}
	if code := <-codes; code != 503 {
		t.Errorf("extra request: got %d", code)
	}
	if len(serving) != 1 || len(queue) != 1 {
		t.Errorf("serving %d, queued %d", len(serving), len(queue))
	}
	if code := get(readyz).Code; code != 503 {
		t.Errorf("busy: /readyz returned %d", code)
	}
	if a, b := <-codes, <-codes; a != 200 || b != 200 {
		t.Errorf("served and queued requests: got %d and %d", a, b)
	}
	if len(serving) != 0 || len(queue) != 0 || completed != 2 || rejected != 1 {
		t.Errorf("at the end: serving %d, queued %d, completed %d, rejected %d", len(serving), len(queue), completed, rejected)
	}
}

func TestProgress(t *testing.T) {
	duration, interval = 300*time.Millisecond, 50*time.Millisecond
	body := get(serve).Body.String()
	if n := strings.Count(body, "<p>"); n < 3 || n != strings.Count(body, "-->")+1 {
		t.Errorf("unexpected progress output: %q", body)
	}
	identity, waiting, done := strings.Index(body, "serving /"), strings.Index(body, "⏳"), strings.Index(body, "⌛ 0.3/0.3s\n")
	if identity < 0 || waiting < identity || done < strings.LastIndex(body, "⏳") {
		t.Errorf("unexpected output: %q", body)
	}
}

package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type nullDeviceTransport struct{}

func (nullDeviceTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("null"))}, nil
}

func TestDeviceStatusInvalidHealthResponse(t *testing.T) {
	original := http.DefaultTransport
	http.DefaultTransport = nullDeviceTransport{}
	t.Cleanup(func() { http.DefaultTransport = original })
	w := httptest.NewRecorder()
	buildMux(&Config{}, nil).ServeHTTP(w, httptest.NewRequest("GET", "/api/device/status", nil))
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"hapticsd":false`) {
		t.Fatalf("status: %d %s", w.Code, w.Body)
	}
}

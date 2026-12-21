package handlers

import (
	"maps"
	"net/http"
	"testing"
)

func TestForwardedHeaders(t *testing.T) {
	h := http.Header{}
	h.Set("X-Hooklet-Token", "secret")
	h.Set("Authorization", "Bearer secret")
	h.Set("Proxy-Authorization", "Basic secret")
	h.Set("Cookie", "session=secret")
	h.Set("X-GitHub-Event", "push")
	h.Add("X-Multi", "a")
	h.Add("X-Multi", "b")

	got := forwardedHeaders(h)
	want := map[string]string{"x-github-event": "push", "x-multi": "a, b"}
	if !maps.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

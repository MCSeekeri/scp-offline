package warcutil

import (
	"net/http"
	"testing"
)

func TestCleanHeadersStripsCookiesAndHopHeaders(t *testing.T) {
	in := http.Header{
		"Content-Type":    {"text/html"},
		"Set-Cookie":      {"session=secret"},
		"Set-Cookie2":     {"legacy=1"},
		"Connection":      {"keep-alive"},
		"X-Custom-Header": {"keep"},
	}
	out := CleanHeaders(in)
	for _, key := range []string{"Set-Cookie", "Set-Cookie2", "Connection"} {
		if _, ok := out[key]; ok {
			t.Fatalf("%s should be stripped from archived headers", key)
		}
	}
	if out.Get("Content-Type") != "text/html" || out.Get("X-Custom-Header") != "keep" {
		t.Fatalf("unexpected cleaned headers: %#v", out)
	}
	if in.Get("Set-Cookie") != "session=secret" {
		t.Fatalf("CleanHeaders mutated its input")
	}
}

package main

import (
	"testing"

	clientauth "github.com/mayankdev-oss/termix/client/auth"
)

func TestResolveServerURLPriority(t *testing.T) {
	saved := &clientauth.Session{ServerURL: "https://saved.example.com"}

	if got := resolveServerURL("http://flag.local:8080", "http://env.local:8080", saved); got != "http://flag.local:8080" {
		t.Errorf("flag precedence failed: got %q", got)
	}
	if got := resolveServerURL("", "http://env.local:8080", saved); got != "http://env.local:8080" {
		t.Errorf("env precedence failed: got %q", got)
	}
	if got := resolveServerURL("", "", saved); got != "https://saved.example.com" {
		t.Errorf("saved session fallback failed: got %q", got)
	}
	if got := resolveServerURL("", "", nil); got != defaultServerURL {
		t.Errorf("default fallback failed: got %q, want %q", got, defaultServerURL)
	}
}

func TestRunVersionFlag(t *testing.T) {
	if err := run([]string{"--version"}); err != nil {
		t.Fatalf("run(--version) unexpected error: %v", err)
	}
}

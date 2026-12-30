package http

import (
	"path/filepath"
	"testing"
)

func TestResolveSamplePath(t *testing.T) {
	base := filepath.Join(t.TempDir(), "samples")

	got, ok := resolveSamplePath(base, "demo.mp4")
	if !ok {
		t.Fatalf("expected demo.mp4 to be allowed")
	}
	want, _ := filepath.Abs(filepath.Join(base, "demo.mp4"))
	if got != want {
		t.Fatalf("expected %q, got %q", want, got)
	}

	blocked := []string{
		"",
		"../secret.txt",
		"..\\secret.txt",
		"sub/../../secret.txt",
		"/etc/passwd",
		`C:\Windows\win.ini`,
		"bad\x00name.mp4",
	}
	for _, rel := range blocked {
		if _, ok := resolveSamplePath(base, rel); ok {
			t.Fatalf("expected %q to be blocked", rel)
		}
	}
}

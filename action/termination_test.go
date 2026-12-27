package action

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestWriteTerminationMessageUsesEnvPath(t *testing.T) {
	path := filepath.Join(t.TempDir(), "termination-log")
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvTerminationMessagePath, path)
	WriteTerminationMessage("the PDF has no text layer")
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "the PDF has no text layer" {
		t.Fatalf("termination message = %q", got)
	}
}

func TestWriteTerminationMessageSkipsWhenNoFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing")
	t.Setenv(EnvTerminationMessagePath, path)
	WriteTerminationMessage("x")
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("a missing termination file must not be created, stat err=%v", err)
	}
}

func TestTruncateUTF8KeepsCharactersWhole(t *testing.T) {
	s := strings.Repeat("é", 10) // 2 bytes each
	got := truncateUTF8(s, 5)
	if !utf8.ValidString(got) || len(got) > 5 {
		t.Fatalf("got %q (%d bytes)", got, len(got))
	}
	if truncateUTF8("short", 100) != "short" {
		t.Fatal("short messages must be unchanged")
	}
}

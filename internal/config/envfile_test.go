package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadDotEnv(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".env")
	content := `# comment
ADMIN_TOKEN_HASHES=abc123
export QUOTED="hello world"
SINGLE='sq'
EMPTY=
BADLINE
   SPACED  =  val  
`
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ADMIN_TOKEN_HASHES", "") // real env wins
	n, err := LoadDotEnv(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := os.Getenv("ADMIN_TOKEN_HASHES"); got != "" {
		t.Fatalf("existing env var was overridden: %q", got)
	}
	if got := os.Getenv("QUOTED"); got != "hello world" {
		t.Fatalf("QUOTED = %q", got)
	}
	if got := os.Getenv("SINGLE"); got != "sq" {
		t.Fatalf("SINGLE = %q", got)
	}
	if got := os.Getenv("EMPTY"); got != "" {
		t.Fatalf("EMPTY = %q", got)
	}
	if n < 4 {
		t.Fatalf("loaded = %d, expected >= 4", n)
	}
}

func TestLoadDotEnvMissingFile(t *testing.T) {
	n, err := LoadDotEnv(filepath.Join(t.TempDir(), "nope.env"))
	if err != nil || n != 0 {
		t.Fatalf("missing file should be a no-op: n=%d err=%v", n, err)
	}
}

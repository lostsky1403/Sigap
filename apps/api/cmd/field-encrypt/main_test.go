package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestKeygen_PrintsOnlyKidAndRefusesOverwrite(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "field.key")
	var stdout, stderr bytes.Buffer
	if code := run([]string{"keygen", "-out", path}, &stdout, &stderr); code != 0 {
		t.Fatalf("keygen exit=%d stderr=%s", code, stderr.String())
	}
	out := stdout.String()
	if !strings.HasPrefix(out, "kid ") || len(strings.Fields(out)) != 2 {
		t.Fatalf("keygen stdout = %q, want only \"kid <kid>\"", out)
	}
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// The key material (second line of the file) must not appear in
	// either output stream.
	lines := strings.Split(strings.TrimSpace(string(body)), "\n")
	if len(lines) != 2 {
		t.Fatalf("key file lines=%d", len(lines))
	}
	if strings.Contains(out, lines[1]) || strings.Contains(stderr.String(), lines[1]) {
		t.Fatal("keygen printed key material")
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("key file mode=%04o, want 0600", info.Mode().Perm())
	}
	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"keygen", "-out", path}, &stdout, &stderr); code == 0 {
		t.Fatal("keygen overwrote an existing key file")
	}
}

func TestRun_UsageErrors(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := run(nil, &stdout, &stderr); code != 2 {
		t.Fatalf("no args exit=%d, want 2", code)
	}
	if code := run([]string{"bogus"}, &stdout, &stderr); code != 2 {
		t.Fatalf("bogus command exit=%d, want 2", code)
	}
	if code := run([]string{"keygen"}, &stdout, &stderr); code != 2 {
		t.Fatalf("keygen without -out exit=%d, want 2", code)
	}
}

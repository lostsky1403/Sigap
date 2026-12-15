package handler

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/sigap/sigap/apps/api/internal/fieldcrypto"
)

// TestMain provisions an ephemeral field-encryption key for the whole
// handler suite when the environment does not already provide one.
// Fase 3 slice 1 made booking/check-in/admin reads fail closed without
// a key, so DB-backed tests need a real (throwaway) key file — never a
// committed fixture key. Tests that exercise the missing/wrong-key
// paths override the environment with t.Setenv.
func TestMain(m *testing.M) {
	if os.Getenv(fieldcrypto.EnvKeyFile) == "" {
		dir, err := os.MkdirTemp("", "sigap-field-key-test")
		if err != nil {
			fmt.Fprintln(os.Stderr, "field key test setup:", err)
			os.Exit(1)
		}
		defer os.RemoveAll(dir)
		master, err := fieldcrypto.GenerateMasterKey()
		if err != nil {
			fmt.Fprintln(os.Stderr, "field key test setup:", err)
			os.Exit(1)
		}
		path := filepath.Join(dir, "field.key")
		if err := fieldcrypto.WriteKeyFile(path, master); err != nil {
			fmt.Fprintln(os.Stderr, "field key test setup:", err)
			os.Exit(1)
		}
		if err := os.Setenv(fieldcrypto.EnvKeyFile, path); err != nil {
			fmt.Fprintln(os.Stderr, "field key test setup:", err)
			os.Exit(1)
		}
	}
	os.Exit(m.Run())
}

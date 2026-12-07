package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadPrecedenceIgnoresLegacyDesktopJson(t *testing.T) {
	root := t.TempDir()
	roaming := filepath.Join(root, "AppData", "Roaming")
	if err := os.MkdirAll(roaming, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("APPDATA", roaming)
	t.Setenv("XDG_CONFIG_HOME", root)
	t.Setenv("HOME", root)
	t.Setenv("USERPROFILE", root)
	t.Setenv("OWNWARD_DATA_DIR", "")

	account, err := AccountRoot()
	if err != nil {
		t.Fatal(err)
	}
	// Even if a broken legacy desktop.json or authority/control.json exists on disk,
	// Load("") strictly resolves to AccountRoot()/Library without reading them.
	if err := os.MkdirAll(account, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(account, "desktop.json"), []byte("broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	legacyAuthDir := filepath.Join(roaming, "Ownward", "authority")
	if err := os.MkdirAll(legacyAuthDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(legacyAuthDir, "control.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}

	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	wantDefault := filepath.Join(account, "Library")
	if c.DataDir != wantDefault {
		t.Fatalf("default DataDir = %q, want %q", c.DataDir, wantDefault)
	}

	envDir := filepath.Join(root, "env-data")
	t.Setenv("OWNWARD_DATA_DIR", envDir)
	c, err = Load("")
	if err != nil || c.DataDir != envDir {
		t.Fatalf("env DataDir = %+v (%v), want %q", c, err, envDir)
	}

	explicitDir := filepath.Join(root, "explicit-data")
	c, err = Load(explicitDir)
	if err != nil || c.DataDir != explicitDir {
		t.Fatalf("explicit DataDir = %+v (%v), want %q", c, err, explicitDir)
	}
}

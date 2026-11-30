package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestTargetPrecedenceAndDamagedBinding(t *testing.T) {
	root := t.TempDir()
	t.Setenv("APPDATA", root)
	t.Setenv("XDG_CONFIG_HOME", root)
	t.Setenv("HOME", root)
	t.Setenv("USERPROFILE", root)
	t.Setenv("OWNWARD_DATA_DIR", "")
	path, err := DesktopStatePath()
	if err != nil {
		t.Fatal(err)
	}
	bound := filepath.Join(root, "selected")
	raw, err := json.MarshalIndent(desktopState{
		Schema:     desktopSchema,
		Release:    "v1",
		Executable: filepath.Join(root, "ownward"),
		Binding:    &desktopBinding{System: "s1", Data: bound},
	}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(raw, '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	c, err := Load("")
	if err != nil || c.DataDir != bound || c.System != "s1" {
		t.Fatal(c, err)
	}
	env := filepath.Join(root, "env")
	t.Setenv("OWNWARD_DATA_DIR", env)
	c, err = Load("")
	if err != nil || c.DataDir != env || c.System != "" {
		t.Fatal(c, err)
	}
	explicit := filepath.Join(root, "explicit")
	c, err = Load(explicit)
	if err != nil || c.DataDir != explicit {
		t.Fatal(c, err)
	}
	t.Setenv("OWNWARD_DATA_DIR", "")
	_ = os.WriteFile(path, []byte("broken"), 0600)
	if _, err = Load(""); err == nil {
		t.Fatal("corrupt binding silently selected another directory")
	}
	if _, err = Load(explicit); err != nil {
		t.Fatal("explicit location blocked by unrelated metadata", err)
	}
}

func TestDefaultAccountLibraryDiscovery(t *testing.T) {
	root := t.TempDir()
	roaming := filepath.Join(root, "AppData", "Roaming")
	if err := os.MkdirAll(roaming, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("APPDATA", roaming)
	t.Setenv("XDG_CONFIG_HOME", root)
	t.Setenv("HOME", root)
	t.Setenv("USERPROFILE", root)
	t.Setenv("OWNWARD_DATA_DIR", "")
	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	account, err := AccountRoot()
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(account, "Library")
	if c.DataDir != want {
		t.Fatalf("got %q, want %q", c.DataDir, want)
	}
}

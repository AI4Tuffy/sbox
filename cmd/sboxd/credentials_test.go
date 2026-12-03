package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestModelKeyCredentialsAndLegacyEnvironment(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CREDENTIALS_DIRECTORY", dir)
	t.Setenv("SBOX_MODEL_KEY", "legacy")
	if key, err := modelKey(); err != nil || key != "legacy" || os.Getenv("SBOX_MODEL_KEY") != "" {
		t.Fatal("expected consumed environment credential")
	}
	path := filepath.Join(dir, "sbox-model-key")
	if err := os.WriteFile(path, []byte("volatile\r\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SBOX_MODEL_KEY", "other")
	if key, err := modelKey(); err != nil || key != "volatile" || os.Getenv("SBOX_MODEL_KEY") != "" {
		t.Fatal("expected service credential to take precedence")
	}
	if err := os.WriteFile(path, []byte("one\ntwo"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := modelKey(); err == nil {
		t.Fatal("expected malformed credential to be rejected")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/dev/null", path); err != nil {
		t.Fatal(err)
	}
	if _, err := modelKey(); err == nil {
		t.Fatal("expected symlink to be rejected")
	}
}

func TestStoredAdminTokenSurvivesRestartAndKeepsOwnerOnlyMode(t *testing.T) {
	root := t.TempDir()
	first, err := storedAdminToken(root)
	if err != nil || len(first) < 16 {
		t.Fatal("first login token unavailable", err)
	}
	again, err := storedAdminToken(root)
	if err != nil || again != first {
		t.Fatal("first login token changed on restart", err)
	}
	path := filepath.Join(root, "admin-token")
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("unexpected admin token mode", err)
	}
	if err := os.WriteFile(path, []byte(first+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	again, err = storedAdminToken(root)
	if err != nil || again != first {
		t.Fatal("newline-terminated login token unreadable", err)
	}
}

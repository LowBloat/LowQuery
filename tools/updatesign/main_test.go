package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LowBloat/LowQuery/internal/updater"
)

// The throwaway key of the updater tests (password throwaway-pass).
var testdata = filepath.Join("..", "..", "internal", "updater", "testdata")

func TestSignWithKeyValueAndKeyPath(t *testing.T) {
	keyFile := filepath.Join(testdata, "throwaway.key")
	keyText, err := os.ReadFile(keyFile)
	if err != nil {
		t.Fatal(err)
	}
	pub, _ := os.ReadFile(filepath.Join(testdata, "throwaway.key.pub"))
	t.Setenv("TAURI_SIGNING_PRIVATE_KEY_PASSWORD", "throwaway-pass")

	for _, value := range []string{string(keyText), keyFile} {
		t.Setenv("TAURI_SIGNING_PRIVATE_KEY", value)
		dir := t.TempDir()
		files := []string{filepath.Join(dir, "LowQuery-1.0.0-linux-x64.deb"), filepath.Join(dir, "LowQuery-1.0.0-linux-x64.rpm")}
		for _, f := range files {
			if err := os.WriteFile(f, []byte("package "+f), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		// Not the key LowQuery trusts: refused unless asked.
		if err := run(files, "", false); err == nil || !strings.Contains(err.Error(), "not the one LowQuery trusts") {
			t.Fatalf("other key accepted: %v", err)
		}
		if err := run(files, "1.0.0", true); err != nil {
			t.Fatal(err)
		}
		for _, f := range files {
			sig, err := os.ReadFile(f + ".sig")
			if err != nil {
				t.Fatal(err)
			}
			if err := updater.VerifyFile(f, string(sig), string(pub), "1.0.0"); err != nil {
				t.Fatalf("%s: %v", f, err)
			}
		}
	}
}

func TestMissingKeyOrWrongPassword(t *testing.T) {
	file := filepath.Join(t.TempDir(), "a.bin")
	_ = os.WriteFile(file, []byte("a"), 0o644)
	t.Setenv("TAURI_SIGNING_PRIVATE_KEY", "")
	if err := run([]string{file}, "", true); err == nil {
		t.Fatal("no key accepted")
	}
	t.Setenv("TAURI_SIGNING_PRIVATE_KEY", filepath.Join(testdata, "throwaway.key"))
	t.Setenv("TAURI_SIGNING_PRIVATE_KEY_PASSWORD", "wrong")
	if err := run([]string{file}, "", true); err == nil {
		t.Fatal("wrong password accepted")
	}
	if _, err := os.Stat(file + ".sig"); err == nil {
		t.Fatal(".sig written")
	}
}

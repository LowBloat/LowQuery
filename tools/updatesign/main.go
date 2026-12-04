// Command updatesign signs release files for the updater, writing
// <file>.sig with exactly what `tauri signer sign` writes: base64 of a
// minisign signature whose trusted comment is
// `timestamp:<unix>\tfile:<name>[\tversion:<version>]`.
//
//	go run ./tools/updatesign [-app-version 1.2.3] [-any-key] <file>...
//
// The key comes from TAURI_SIGNING_PRIVATE_KEY (the base64 key, or a path to
// a file holding it) and its password from TAURI_SIGNING_PRIVATE_KEY_PASSWORD
// (may be empty or unset). The key must match updater.PublicKey, the key
// every install trusts, unless -any-key is given.
package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"time"

	"aead.dev/minisign"

	"github.com/LowBloat/LowQuery/internal/updater"
)

func main() {
	version := flag.String("app-version", "", "bind the signatures to this app version (as tauri build does)")
	anyKey := flag.Bool("any-key", false, "sign even when the key is not the one LowQuery trusts")
	flag.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: updatesign [-app-version X] [-any-key] <file>...")
		flag.PrintDefaults()
	}
	flag.Parse()
	if flag.NArg() == 0 {
		flag.Usage()
		os.Exit(2)
	}
	if err := run(flag.Args(), *version, *anyKey); err != nil {
		fmt.Fprintln(os.Stderr, "updatesign:", err)
		os.Exit(1)
	}
}

func run(files []string, version string, anyKey bool) error {
	key, err := keyFromEnv()
	if err != nil {
		return err
	}
	if !anyKey {
		trusted, err := updater.ParsePublicKey(updater.PublicKey)
		if err != nil {
			return err
		}
		if key.ID() != trusted.ID() {
			return fmt.Errorf("the private key (%X) is not the one LowQuery trusts (%X); pass -any-key to sign anyway", key.ID(), trusted.ID())
		}
	}
	for _, file := range files {
		sig, err := updater.SignFile(key, file, version, time.Now())
		if err != nil {
			return fmt.Errorf("%s: %w", file, err)
		}
		if err := os.WriteFile(file+".sig", []byte(sig), 0o644); err != nil {
			return err
		}
		fmt.Println("signed", file+".sig")
	}
	return nil
}

// keyFromEnv reads the key the way tauri build does: the variable holds the
// key itself or the path of a file holding it.
func keyFromEnv() (minisign.PrivateKey, error) {
	value := os.Getenv("TAURI_SIGNING_PRIVATE_KEY")
	if value == "" {
		return minisign.PrivateKey{}, errors.New("TAURI_SIGNING_PRIVATE_KEY is not set")
	}
	if info, err := os.Stat(value); err == nil && !info.IsDir() {
		data, err := os.ReadFile(value)
		if err != nil {
			return minisign.PrivateKey{}, fmt.Errorf("could not read the private key file: %w", err)
		}
		value = string(data)
	}
	return updater.LoadSecretKey(value, os.Getenv("TAURI_SIGNING_PRIVATE_KEY_PASSWORD"))
}

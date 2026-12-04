//go:build !windows

package profiles

import (
	"errors"

	"github.com/zalando/go-keyring"
)

// macOS Keychain and the Secret Service keep the service and account the
// Rust keyring crate used, so passwords saved by earlier releases are found.

func getSecret(id string) (string, bool, error) {
	pw, err := keyring.Get(keyringService, id)
	if errors.Is(err, keyring.ErrNotFound) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return pw, true, nil
}

func setSecret(id, password string) error {
	return keyring.Set(keyringService, id, password)
}

func deleteSecret(id string) error {
	err := keyring.Delete(keyringService, id)
	if errors.Is(err, keyring.ErrNotFound) {
		return nil
	}
	return err
}

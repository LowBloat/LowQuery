//go:build windows

package profiles

import (
	"errors"
	"unicode/utf16"

	"github.com/danieljoos/wincred"
	"golang.org/x/sys/windows"
)

// Windows Credential Manager entries use the layout of the Rust keyring
// crate the first LowQuery releases used: target "<id>.<service>", user
// "<id>", the password as UTF-16LE. Keeping it lets passwords saved by those
// releases keep working.

func target(id string) string { return id + "." + keyringService }

func getSecret(id string) (string, bool, error) {
	cred, err := wincred.GetGenericCredential(target(id))
	if errors.Is(err, windows.ERROR_NOT_FOUND) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return decodeUTF16(cred.CredentialBlob), true, nil
}

func setSecret(id, password string) error {
	cred := wincred.NewGenericCredential(target(id))
	cred.UserName = id
	cred.CredentialBlob = encodeUTF16(password)
	cred.Persist = wincred.PersistEnterprise
	return cred.Write()
}

func deleteSecret(id string) error {
	cred, err := wincred.GetGenericCredential(target(id))
	if errors.Is(err, windows.ERROR_NOT_FOUND) {
		return nil
	}
	if err != nil {
		return err
	}
	return cred.Delete()
}

func encodeUTF16(s string) []byte {
	units := utf16.Encode([]rune(s))
	out := make([]byte, 2*len(units))
	for i, u := range units {
		out[2*i] = byte(u)
		out[2*i+1] = byte(u >> 8)
	}
	return out
}

func decodeUTF16(b []byte) string {
	units := make([]uint16, len(b)/2)
	for i := range units {
		units[i] = uint16(b[2*i]) | uint16(b[2*i+1])<<8
	}
	return string(utf16.Decode(units))
}

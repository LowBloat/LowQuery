package updater

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"aead.dev/minisign"
)

// Signatures are Tauri updater signatures: base64 of a minisign signature
// file. tauri signer sign writes them with the untrusted comment below and a
// trusted comment of tab-separated fields, `timestamp:<unix>\tfile:<name>`
// and, when signed for a version, `\tversion:<version>`.
const untrustedComment = "signature from tauri secret key"

// ErrBadSignature reports a package that does not match its signature.
var ErrBadSignature = errors.New("the update's signature does not match: it was not installed")

// ParsePublicKey decodes a Tauri public key (base64 of a minisign public key
// file).
func ParsePublicKey(encoded string) (minisign.PublicKey, error) {
	var key minisign.PublicKey
	text, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encoded))
	if err != nil {
		return key, fmt.Errorf("invalid public key: %w", err)
	}
	if err := key.UnmarshalText(bytes.TrimSpace(text)); err != nil {
		return key, fmt.Errorf("invalid public key: %w", err)
	}
	return key, nil
}

// ParseSignature decodes a Tauri signature (base64 of a minisign signature).
func ParseSignature(encoded string) (minisign.Signature, error) {
	var sig minisign.Signature
	text, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encoded))
	if err != nil {
		return sig, fmt.Errorf("invalid signature: %w", err)
	}
	if err := sig.UnmarshalText(text); err != nil {
		return sig, fmt.Errorf("invalid signature: %w", err)
	}
	return sig, nil
}

// VerifyFile checks the file at path against signature with publicKey, as
// the Tauri updater does: minisign signature (prehashed or legacy) and, when
// the trusted comment names a version, that it is the announced one.
func VerifyFile(path, signature, publicKey, announcedVersion string) error {
	key, err := ParsePublicKey(publicKey)
	if err != nil {
		return err
	}
	sig, err := ParseSignature(signature)
	if err != nil {
		return err
	}
	if sig.KeyID != key.ID() {
		return fmt.Errorf("%w (signed with key %X, expected %X)", ErrBadSignature, sig.KeyID, key.ID())
	}
	raw, _ := base64.StdEncoding.DecodeString(strings.TrimSpace(signature))
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	var ok bool
	if sig.Algorithm == minisign.HashEdDSA {
		r := minisign.NewReader(f)
		if _, err := io.Copy(io.Discard, r); err != nil {
			return err
		}
		ok = r.Verify(key, raw)
	} else {
		data, err := io.ReadAll(f)
		if err != nil {
			return err
		}
		ok = minisign.Verify(key, data, raw)
	}
	if !ok {
		return ErrBadSignature
	}
	// The trusted comment is covered by the signature, so it is only read
	// once the signature holds.
	return checkSignedVersion(sig.TrustedComment, announcedVersion)
}

// checkSignedVersion rejects a manifest that pairs a version number with the
// package of another release.
func checkSignedVersion(trustedComment, announced string) error {
	signed, ok := signedVersion(trustedComment)
	if !ok {
		return nil
	}
	if strings.TrimPrefix(signed, "v") == strings.TrimPrefix(announced, "v") {
		return nil
	}
	return fmt.Errorf("the update was signed for version %s, not %s: it was not installed", signed, announced)
}

func signedVersion(trustedComment string) (string, bool) {
	for _, field := range strings.Split(trustedComment, "\t") {
		if v, ok := strings.CutPrefix(field, "version:"); ok {
			return v, true
		}
	}
	return "", false
}

// LoadSecretKey decodes a Tauri private key (base64 of a minisign secret key
// file, usually scrypt-encrypted) with its password, which may be empty.
func LoadSecretKey(encoded, password string) (minisign.PrivateKey, error) {
	text := []byte(strings.TrimSpace(encoded))
	if !bytes.HasPrefix(text, []byte("untrusted comment:")) {
		decoded, err := base64.StdEncoding.DecodeString(string(text))
		if err != nil {
			return minisign.PrivateKey{}, errors.New("the private key is not valid base64")
		}
		text = bytes.TrimSpace(decoded)
	}
	text = bytes.ReplaceAll(text, []byte("\r\n"), []byte("\n"))
	if minisign.IsEncrypted(text) {
		key, err := minisign.DecryptKey(password, text)
		if err != nil {
			return minisign.PrivateKey{}, errors.New("could not decrypt the private key: wrong password?")
		}
		return key, nil
	}
	var key minisign.PrivateKey
	if err := key.UnmarshalText(text); err != nil {
		return minisign.PrivateKey{}, errors.New("the private key is not a minisign secret key")
	}
	return key, nil
}

// SignFile signs the file at path as tauri signer sign does and returns the
// content of its .sig file. version, when not empty, is bound into the
// trusted comment.
func SignFile(key minisign.PrivateKey, path, version string, now time.Time) (string, error) {
	name := filepath.Base(path)
	if strings.ContainsAny(name, "\t\r\n") {
		return "", fmt.Errorf("%q cannot be signed: its name contains a tab or newline", name)
	}
	if strings.ContainsAny(version, "\t\r\n") {
		return "", fmt.Errorf("version %q contains a tab or newline", version)
	}
	comment := "timestamp:" + strconv.FormatInt(now.Unix(), 10) + "\tfile:" + name
	if version != "" {
		comment += "\tversion:" + version
	}
	return signFileWithComment(key, path, comment)
}

func signFileWithComment(key minisign.PrivateKey, path, trustedComment string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	r := minisign.NewReader(f)
	if _, err := io.Copy(io.Discard, r); err != nil {
		return "", err
	}
	// Prehashed (BLAKE2b-512) like rust-minisign; the text ends with a newline
	// like its SignatureBox, so the bytes match what Tauri writes.
	text := r.SignWithComments(key, trustedComment, untrustedComment)
	return base64.StdEncoding.EncodeToString(text), nil
}

package updater

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"aead.dev/minisign"
)

// testdata holds a throwaway key made with `tauri signer generate -p
// throwaway-pass` (tauri-cli 2.12.3) and payload.bin signed by `tauri signer
// sign`, without and with --app-version 1.2.3. other.key.pub is an unrelated
// key.
const throwawayPassword = "throwaway-pass"

func readTestdata(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func throwawayKey(t *testing.T) minisign.PrivateKey {
	t.Helper()
	key, err := LoadSecretKey(readTestdata(t, "throwaway.key"), throwawayPassword)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func TestPublicKeyMatchesTauriConfig(t *testing.T) {
	key, err := ParsePublicKey(PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	if key.ID() != 0xC3B42EFDD4E426AB {
		t.Fatalf("key id %X", key.ID())
	}
	raw, err := os.ReadFile(filepath.Join("..", "..", "src-tauri", "tauri.conf.json"))
	if errors.Is(err, os.ErrNotExist) {
		t.Skip("src-tauri is gone")
	}
	if err != nil {
		t.Fatal(err)
	}
	var conf struct {
		Plugins struct {
			Updater struct {
				Pubkey string `json:"pubkey"`
			} `json:"updater"`
		} `json:"plugins"`
	}
	if err := json.Unmarshal(raw, &conf); err != nil {
		t.Fatal(err)
	}
	if conf.Plugins.Updater.Pubkey != PublicKey {
		t.Fatal("updater.PublicKey differs from plugins.updater.pubkey in tauri.conf.json")
	}
}

func TestVerifyTauriSignatures(t *testing.T) {
	pub := readTestdata(t, "throwaway.key.pub")
	payload := filepath.Join("testdata", "payload.bin")
	plain := readTestdata(t, "payload.bin.sig")
	versioned := readTestdata(t, "payload.bin.v1.2.3.sig")

	if err := VerifyFile(payload, plain, pub, "4.5.6"); err != nil {
		t.Fatalf("unversioned signature: %v", err)
	}
	for _, v := range []string{"1.2.3", "v1.2.3"} {
		if err := VerifyFile(payload, versioned, pub, v); err != nil {
			t.Fatalf("versioned signature, %s: %v", v, err)
		}
	}
	if err := VerifyFile(payload, versioned, pub, "1.2.4"); err == nil || !strings.Contains(err.Error(), "signed for version 1.2.3") {
		t.Fatalf("version mismatch accepted: %v", err)
	}
}

func TestVerifyRejectsTamperedFile(t *testing.T) {
	data := []byte(readTestdata(t, "payload.bin"))
	data[100] ^= 1
	path := filepath.Join(t.TempDir(), "payload.bin")
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	err := VerifyFile(path, readTestdata(t, "payload.bin.sig"), readTestdata(t, "throwaway.key.pub"), "")
	if !errors.Is(err, ErrBadSignature) {
		t.Fatalf("got %v", err)
	}
}

func TestVerifyRejectsWrongKey(t *testing.T) {
	err := VerifyFile(filepath.Join("testdata", "payload.bin"), readTestdata(t, "payload.bin.sig"), readTestdata(t, "other.key.pub"), "")
	if !errors.Is(err, ErrBadSignature) {
		t.Fatalf("got %v", err)
	}
	// Nor the key LowQuery ships with.
	err = VerifyFile(filepath.Join("testdata", "payload.bin"), readTestdata(t, "payload.bin.sig"), PublicKey, "")
	if !errors.Is(err, ErrBadSignature) {
		t.Fatalf("got %v", err)
	}
}

func TestVerifyRejectsTamperedTrustedComment(t *testing.T) {
	text, _ := base64.StdEncoding.DecodeString(readTestdata(t, "payload.bin.v1.2.3.sig"))
	forged := strings.Replace(string(text), "version:1.2.3", "version:9.9.9", 1)
	sig := base64.StdEncoding.EncodeToString([]byte(forged))
	err := VerifyFile(filepath.Join("testdata", "payload.bin"), sig, readTestdata(t, "throwaway.key.pub"), "9.9.9")
	if !errors.Is(err, ErrBadSignature) {
		t.Fatalf("got %v", err)
	}
}

// The .sig SignFile writes has the layout tauri signer sign writes; Ed25519
// signatures from rust-minisign are randomized, so the bytes differ only in
// the signatures and the timestamp.
func TestSignMatchesTauriFormat(t *testing.T) {
	key := throwawayKey(t)
	payload := filepath.Join("testdata", "payload.bin")
	now := time.Unix(1796409937, 0)
	for _, version := range []string{"", "1.2.3"} {
		got, err := SignFile(key, payload, version, now)
		if err != nil {
			t.Fatal(err)
		}
		if strings.ContainsAny(got, "\r\n") {
			t.Fatal(".sig content must be one base64 line without a newline")
		}
		want := readTestdata(t, "payload.bin.sig")
		comment := "timestamp:1796409937\tfile:payload.bin"
		if version != "" {
			want = readTestdata(t, "payload.bin.v1.2.3.sig")
			comment += "\tversion:1.2.3"
		}
		gotText, _ := base64.StdEncoding.DecodeString(got)
		wantText, _ := base64.StdEncoding.DecodeString(want)
		gl, wl := strings.Split(string(gotText), "\n"), strings.Split(string(wantText), "\n")
		if len(gl) != 5 || len(wl) != 5 || gl[4] != "" || wl[4] != "" {
			t.Fatalf("line layout: got %q want %q", gl, wl)
		}
		if gl[0] != wl[0] {
			t.Fatalf("untrusted comment %q, want %q", gl[0], wl[0])
		}
		// Algorithm (ED, prehashed) and key id lead the signature line.
		if gl[1][:12] != wl[1][:12] || len(gl[1]) != len(wl[1]) || len(gl[3]) != len(wl[3]) {
			t.Fatalf("signature line %q, want like %q", gl[1], wl[1])
		}
		if gl[2] != "trusted comment: "+comment {
			t.Fatalf("trusted comment %q", gl[2])
		}
		if err := VerifyFile(payload, got, readTestdata(t, "throwaway.key.pub"), "1.2.3"); err != nil {
			t.Fatal(err)
		}
	}
}

func TestLoadSecretKey(t *testing.T) {
	encoded := readTestdata(t, "throwaway.key")
	if _, err := LoadSecretKey(encoded, "wrong"); err == nil {
		t.Fatal("wrong password accepted")
	}
	if _, err := LoadSecretKey("not base64!", ""); err == nil {
		t.Fatal("garbage accepted")
	}
	// The decoded key file (minisign's own format) works too.
	text, _ := base64.StdEncoding.DecodeString(encoded)
	key, err := LoadSecretKey(string(text), throwawayPassword)
	if err != nil {
		t.Fatal(err)
	}
	pub, _ := ParsePublicKey(readTestdata(t, "throwaway.key.pub"))
	if key.ID() != pub.ID() {
		t.Fatalf("key id %X, public key id %X", key.ID(), pub.ID())
	}
	// An unencrypted key.
	raw, _ := key.MarshalText()
	if _, err := LoadSecretKey(base64.StdEncoding.EncodeToString(raw), ""); err != nil {
		t.Fatal(err)
	}
}

func TestSignRejectsTabInName(t *testing.T) {
	if _, err := SignFile(throwawayKey(t), "a\tb", "", time.Now()); err == nil {
		t.Fatal("tab accepted")
	}
	if _, err := SignFile(throwawayKey(t), filepath.Join("testdata", "payload.bin"), "1\n2", time.Now()); err == nil {
		t.Fatal("newline in version accepted")
	}
}

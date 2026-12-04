//go:build windows

package profiles

import (
	"bytes"
	"testing"
)

// Passwords saved by the Rust releases are UTF-16LE blobs under
// "<id>.dev.lowbloat.lowquery".
func TestCredentialLayoutMatchesRustKeyring(t *testing.T) {
	if got := target("abc"); got != "abc.dev.lowbloat.lowquery" {
		t.Fatalf("target = %q", got)
	}
	blob := encodeUTF16("sénha€1")
	want := []byte{'s', 0, 0xE9, 0, 'n', 0, 'h', 0, 'a', 0, 0xAC, 0x20, '1', 0}
	if !bytes.Equal(blob, want) {
		t.Fatalf("blob = %v, want %v", blob, want)
	}
	if got := decodeUTF16(blob); got != "sénha€1" {
		t.Fatalf("round trip = %q", got)
	}
}

package textcodec

import "testing"

func TestDecode(t *testing.T) {
	cases := []struct {
		in       []byte
		text     string
		encoding string
	}{
		{[]byte("select 'ã'"), "select 'ã'", "UTF-8"},
		{append([]byte{0xEF, 0xBB, 0xBF}, "x"...), "x", "UTF-8"},
		{[]byte{0xFF, 0xFE, 'a', 0, 0xE3, 0}, "aã", "UTF-16"},
		{[]byte{0xFE, 0xFF, 0, 'a', 0, 0xE3}, "aã", "UTF-16"},
		{[]byte{'n', 0xE3, 'o', ' ', 0x80}, "não €", "Windows-1252"},
	}
	for _, c := range cases {
		text, enc := Decode(c.in)
		if text != c.text || enc != c.encoding {
			t.Errorf("Decode(%v) = %q, %s; want %q, %s", c.in, text, enc, c.text, c.encoding)
		}
	}
}

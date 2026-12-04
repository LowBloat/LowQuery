package drivers

import (
	"reflect"
	"testing"
)

func TestFirstKeywordsSkipComments(t *testing.T) {
	cases := []struct {
		sql  string
		n    int
		want []string
	}{
		{"-- x\n /* y */ begin transaction", 2, []string{"BEGIN", "TRANSACTION"}},
		{"  select(1)", 3, []string{"SELECT"}},
		{"", 2, []string{}},
	}
	for _, c := range cases {
		if got := FirstKeywords(c.sql, c.n); !reflect.DeepEqual(got, c.want) {
			t.Errorf("FirstKeywords(%q, %d) = %q, want %q", c.sql, c.n, got, c.want)
		}
	}
}

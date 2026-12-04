package ojson

import (
	"strings"
	"testing"
)

func TestKeepsOrderAndRewrites(t *testing.T) {
	v, err := Parse([]byte(`{"z": 1, "a": {"y": [1.50, "<x>", true, null]}, "m": 2, "z": 3}`))
	if err != nil {
		t.Fatal(err)
	}
	o := Obj(v)
	if strings.Join(o.Keys(), ",") != "z,a,m" {
		t.Fatal(o.Keys())
	}
	// A repeated key keeps its place and its last value.
	if o.Get("z").(interface{ String() string }).String() != "3" {
		t.Fatal(o.Get("z"))
	}
	o.Set("a", "x")
	o.Set("new", NewObject())
	out, err := Pretty(o)
	if err != nil {
		t.Fatal(err)
	}
	want := "{\n  \"z\": 3,\n  \"a\": \"x\",\n  \"m\": 2,\n  \"new\": {}\n}"
	if string(out) != want {
		t.Fatalf("%s", out)
	}
	v, _ = Parse([]byte(`{"a": [1.50, "<x>"]}`))
	out, _ = Pretty(v)
	if string(out) != "{\n  \"a\": [\n    1.50,\n    \"<x>\"\n  ]\n}" {
		t.Fatalf("%s", out)
	}
}

func TestRejectsBadInput(t *testing.T) {
	for _, bad := range []string{"", "  ", "{", "{} {}", "[1,]", "{\"a\" 1}", "x"} {
		if _, err := Parse([]byte(bad)); err == nil {
			t.Fatalf("parsed %q", bad)
		}
	}
	var nilObj *Object
	if nilObj.Get("a") != nil || nilObj.Has("a") || nilObj.Len() != 0 || nilObj.Field("a") != nil {
		t.Fatal("nil object")
	}
}

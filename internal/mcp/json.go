package mcp

import (
	"bytes"
	"encoding/json"
)

// field is one member of an obj.
type field struct {
	K string
	V any
}

// obj is a JSON object that keeps its keys in the order they were added, so
// tool definitions and results read in a natural order.
type obj []field

func (o obj) MarshalJSON() ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteByte('{')
	for i, f := range o {
		if i > 0 {
			buf.WriteByte(',')
		}
		k, err := marshal(f.K)
		if err != nil {
			return nil, err
		}
		buf.Write(k)
		buf.WriteByte(':')
		v, err := marshal(f.V)
		if err != nil {
			return nil, err
		}
		buf.Write(v)
	}
	buf.WriteByte('}')
	return buf.Bytes(), nil
}

// set replaces the value of k, or adds k at the end.
func (o *obj) set(k string, v any) {
	for i := range *o {
		if (*o)[i].K == k {
			(*o)[i].V = v
			return
		}
	}
	*o = append(*o, field{k, v})
}

// get returns the value of k.
func (o obj) get(k string) (any, bool) {
	for _, f := range o {
		if f.K == k {
			return f.V, true
		}
	}
	return nil, false
}

// without returns o without the given keys.
func (o obj) without(keys ...string) obj {
	out := make(obj, 0, len(o))
outer:
	for _, f := range o {
		for _, k := range keys {
			if f.K == k {
				continue outer
			}
		}
		out = append(out, f)
	}
	return out
}

// marshal is json.Marshal without HTML escaping (<, > and & stay as they
// are, as in SQL text).
func marshal(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

package dag

import (
	"bytes"
	"testing"
)

func TestWriteInput(t *testing.T) {
	in := []byte(`{"a": 1, "b": [true]}`)
	cases := []struct {
		name         string
		raw, compact bool
		want         string
	}{
		{"pretty", false, false, "{\n  \"a\": 1,\n  \"b\": [\n    true\n  ]\n}\n"},
		{"json", false, true, `{"a":1,"b":[true]}` + "\n"},
		{"raw", true, false, `{"a": 1, "b": [true]}`},
	}
	for _, tc := range cases {
		var buf bytes.Buffer
		if err := writeInput(&buf, in, tc.raw, tc.compact); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if buf.String() != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, buf.String(), tc.want)
		}
	}
}

package dapserver

import (
	"testing"

	"github.com/nikeee/cappu/internal/jdwp"
)

// parseValue on primitives and null needs no VM.
func TestParseValue(t *testing.T) {
	s := &Session{}
	good := []struct {
		text, signature string
		want            jdwp.Value
	}{
		{"true", "Z", jdwp.Value{Tag: jdwp.TagBoolean, Bool: true}},
		{" false ", "Z", jdwp.Value{Tag: jdwp.TagBoolean}},
		{"'a'", "C", jdwp.Value{Tag: jdwp.TagChar, Int: 'a'}},
		{`'\n'`, "C", jdwp.Value{Tag: jdwp.TagChar, Int: '\n'}},
		{`'\''`, "C", jdwp.Value{Tag: jdwp.TagChar, Int: '\''}},
		{`'\\'`, "C", jdwp.Value{Tag: jdwp.TagChar, Int: '\\'}},
		{`'\0'`, "C", jdwp.Value{Tag: jdwp.TagChar, Int: 0}},
		{`'\u0041'`, "C", jdwp.Value{Tag: jdwp.TagChar, Int: 'A'}},
		{`'\uD83D'`, "C", jdwp.Value{Tag: jdwp.TagChar, Int: 0xD83D}},
		{"'\u00e9'", "C", jdwp.Value{Tag: jdwp.TagChar, Int: 0xe9}},
		{"65", "C", jdwp.Value{Tag: jdwp.TagChar, Int: 65}},
		{"-128", "B", jdwp.Value{Tag: jdwp.TagByte, Int: -128}},
		{"32767", "S", jdwp.Value{Tag: jdwp.TagShort, Int: 32767}},
		{"-2147483648", "I", jdwp.Value{Tag: jdwp.TagInt, Int: -2147483648}},
		{"0x10", "I", jdwp.Value{Tag: jdwp.TagInt, Int: 16}},
		{"9223372036854775807L", "J", jdwp.Value{Tag: jdwp.TagLong, Int: 9223372036854775807}},
		{"1.5f", "F", jdwp.Value{Tag: jdwp.TagFloat, Float: 1.5}},
		{"-2.5e3", "D", jdwp.Value{Tag: jdwp.TagDouble, Float: -2500}},
		{"null", "Ljava/util/List;", jdwp.Value{Tag: jdwp.TagObject, Object: true}},
		{"null", "[I", jdwp.Value{Tag: jdwp.TagArray, Object: true}},
	}
	for _, c := range good {
		got, err := s.parseValue(c.text, c.signature)
		if err != nil || got != c.want {
			t.Errorf("parseValue(%q, %q) = %+v, %v; want %+v", c.text, c.signature, got, err, c.want)
		}
	}
	bad := []struct{ text, signature string }{
		{"1", "Z"}, {"TRUE", "Z"}, {"", "Z"},
		{"'ab'", "C"}, {"''", "C"}, {"70000", "C"}, {"a", "C"}, {`'\'`, "C"}, {`'\q'`, "C"},
		{`'\u12'`, "C"}, {"'\U0001F600'", "C"},
		{"128", "B"}, {"-32769", "S"}, {"2147483648", "I"}, {"1.5", "I"}, {"5L", "I"}, {"", "I"},
		{"x", "D"}, {"1e40", "F"},
		{"new Foo()", "Lapp/Foo;"}, {"7", "Ljava/lang/Integer;"},
		{`"s"`, "Lapp/Foo;"}, {`"s"`, "[Ljava/lang/String;"}, {`"unterminated`, "Ljava/lang/String;"},
	}
	for _, c := range bad {
		if got, err := s.parseValue(c.text, c.signature); err == nil {
			t.Errorf("parseValue(%q, %q) = %+v, want an error", c.text, c.signature, got)
		}
	}
}

func TestRenderChar(t *testing.T) {
	for c, want := range map[uint16]string{
		'x': `'x'`, '\'': `'\''`, '\\': `'\\'`, '\n': `'\n'`, '"': `'"'`, 0: `'\u0000'`,
		0xe9: "'\u00e9'", 0xD83D: `'\uD83D'`, 0x7f: `'\u007F'`,
	} {
		if got := renderChar(c); got != want {
			t.Errorf("renderChar(%#x) = %s, want %s", c, got, want)
		}
		// What is shown can be typed back in.
		if back, ok := parseChar(want[1 : len(want)-1]); !ok || back != c {
			t.Errorf("parseChar(%s) = %#x %v, want %#x", want, back, ok, c)
		}
	}
}

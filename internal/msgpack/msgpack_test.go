package msgpack

import (
	"bytes"
	"math"
	"testing"
)

func TestRoundTripTypes(t *testing.T) {
	payload := map[string]any{
		"nil":      nil,
		"bool_t":   true,
		"bool_f":   false,
		"pos_fix":  42,
		"neg_fix":  -15,
		"int8":     -100,
		"int16":    -20000,
		"int32":    -12345678,
		"int64":    int64(-90000000000),
		"uint16":   50000,
		"uint32":   uint32(3000000000),
		"uint64":   uint64(math.MaxUint64),
		"float64":  18.344629287719727,
		"str_fix":  "大萝卜",
		"str_long": string(bytes.Repeat([]byte("a"), 300)),
		"bin":      []byte{0x01, 0x02, 0xff},
		"arr":      []any{1, "two", true, nil, 3.5},
		"nested": map[string]any{
			"co2": map[string]any{"valid": true, "value": 445},
		},
	}

	raw, err := Marshal(payload)
	if err != nil {
		t.Fatalf("Marshal failed: %v", err)
	}
	decoded, err := Unmarshal(raw)
	if err != nil {
		t.Fatalf("Unmarshal failed: %v", err)
	}
	m, ok := decoded.(map[string]any)
	if !ok {
		t.Fatalf("expected map, got %T", decoded)
	}
	if m["str_fix"] != "大萝卜" {
		t.Fatalf("expected 大萝卜, got %v", m["str_fix"])
	}
	if m["uint64"] != uint64(math.MaxUint64) {
		t.Fatalf("uint64 mismatch: %v", m["uint64"])
	}
	if math.Abs(m["float64"].(float64)-18.344629287719727) > 1e-9 {
		t.Fatalf("float64 mismatch: %v", m["float64"])
	}
	if b, ok := m["bin"].([]byte); !ok || !bytes.Equal(b, []byte{0x01, 0x02, 0xff}) {
		t.Fatalf("bin mismatch: %v", m["bin"])
	}
}

func TestUnmarshalFloat32AndTruncated(t *testing.T) {
	// float32(12.5) -> 0xca 0x41 0x48 0x00 0x00
	v, err := Unmarshal([]byte{0xca, 0x41, 0x48, 0x00, 0x00})
	if err != nil {
		t.Fatalf("float32 decode failed: %v", err)
	}
	if v.(float64) != 12.5 {
		t.Fatalf("expected 12.5, got %v", v)
	}

	// Truncated payloads should return errors, never panic.
	badInputs := [][]byte{
		{},
		{0xd9, 0x05, 'a', 'b'},
		{0xde, 0x00, 0x02, 0xa1, 'a'},
		{0xc4, 0x10, 0x01},
		{0xcb, 0x00, 0x01},
	}
	for i, in := range badInputs {
		if _, err := Unmarshal(in); err == nil {
			t.Fatalf("case %d: expected error for truncated input", i)
		}
	}
}

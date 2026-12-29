package tools

import (
	"bytes"
	"compress/zlib"
	"crypto/rand"
	"strconv"
	"strings"
	"testing"
)

// testEncode85Lines mirrors git's encode_85 + chunk_and_encode85
// (base85.c) so round-trip tests exercise the same line format real git
// produces: length char ('A'-'Z' = 1-26 bytes, 'a'-'z' = 27-52), then
// ceil(bytes/4)*5 base85 chars per line, MSB-first digits, big-endian
// bytes, 5 chars emitted per group even when the group is partial.
func testEncode85Lines(data []byte) []string {
	var lines []string
	for len(data) > 0 {
		n := len(data)
		if n > base85ChunkBytes {
			n = base85ChunkBytes
		}
		chunk := data[:n]
		data = data[n:]
		var lengthChar byte
		if n <= 26 {
			lengthChar = byte('A' + n - 1)
		} else {
			lengthChar = byte('a' + n - 27)
		}
		var payload strings.Builder
		for i := 0; i < n; i += 4 {
			group := chunk[i:]
			if len(group) > 4 {
				group = group[:4]
			}
			var acc uint32
			for j := 0; j < 4; j++ {
				acc <<= 8
				if j < len(group) {
					acc |= uint32(group[j])
				}
			}
			var digits [5]byte
			for k := 4; k >= 0; k-- {
				digits[k] = base85Alphabet[acc%85]
				acc /= 85
			}
			payload.Write(digits[:])
		}
		lines = append(lines, string(lengthChar)+payload.String())
	}
	return lines
}

// appendVarint appends one git delta-format varint (7 bits per byte, MSB
// continuation).
func appendVarint(b []byte, v uint64) []byte {
	for {
		c := byte(v & 0x7f)
		v >>= 7
		if v != 0 {
			b = append(b, c|0x80)
		} else {
			return append(b, c)
		}
	}
}

// testDeflate zlib-deflates at level 1, matching git's binary payload
// compression (zlib header 78 01).
func testDeflate(t *testing.T, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w, err := zlib.NewWriterLevel(&buf, 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// testDeltaProgram builds a delta program header (src/dst varints) plus a
// dummy instruction tail; only the header is ever read by the broker.
func testDeltaProgram(src, dst uint64) []byte {
	program := appendVarint(nil, src)
	program = appendVarint(program, dst)
	return append(program, 0x91, 0x00, 0x01, 0x41) // copy-ish instruction bytes
}

func TestDecodeBase85LineGitVector(t *testing.T) {
	// Real git output (git 2.56) for an empty blob's literal payload:
	// length char 'H' = 8 bytes; the zlib stream of empty input at
	// level 1 (78 01) + empty fixed-huffman block (03 00) + adler32 of
	// empty input (00 00 00 01).
	got, err := decodeBase85Line("HcmV?d00001")
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	want := []byte{0x78, 0x01, 0x03, 0x00, 0x00, 0x00, 0x00, 0x01}
	if !bytes.Equal(got, want) {
		t.Errorf("decoded = % x, want % x", got, want)
	}
}

func TestBase85RoundTrip(t *testing.T) {
	// Sizes covering partial groups (n%4 != 0), the 26/27 length-char
	// boundary, the 52-byte chunk boundary, and multi-line payloads.
	for _, n := range []int{1, 2, 3, 4, 5, 8, 25, 26, 27, 28, 51, 52, 53, 100, 300, 1000} {
		data := make([]byte, n)
		if _, err := rand.Read(data); err != nil {
			t.Fatal(err)
		}
		lines := testEncode85Lines(data)
		if err := validateBase85Lines(lines); err != nil {
			t.Errorf("size %d: validate: %v", n, err)
			continue
		}
		var decoded []byte
		for _, line := range lines {
			b, err := decodeBase85Line(line)
			if err != nil {
				t.Fatalf("size %d: decode: %v", n, err)
			}
			decoded = append(decoded, b...)
		}
		if !bytes.Equal(decoded, data) {
			t.Errorf("size %d: round trip mismatch (%d bytes decoded)", n, len(decoded))
		}
	}
}

func TestDecodeBase85LineErrors(t *testing.T) {
	cases := []struct {
		name string
		line string
		want string
	}{
		{"empty", "", "empty"},
		{"bad length char", "0cmV?d00001", "length char"},
		{"char count mismatch short", "HcmV?d0000", "declares 8 bytes (10 chars) but carries 9"},
		{"char count mismatch long", "HcmV?d00001x", "declares 8 bytes (10 chars) but carries 11"},
		{"bad alphabet char", "HcmV?d0000,", "invalid base85 char"},
		{"group overflow", "z" + strings.Repeat("~", 65), "overflows 32 bits"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := decodeBase85Line(tc.line); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("decodeBase85Line(%q) err = %v, want containing %q", tc.line, err, tc.want)
			}
			if err := validateBase85Line(tc.line); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("validateBase85Line(%q) err = %v, want containing %q", tc.line, err, tc.want)
			}
		})
	}
}

func TestDeltaVarint(t *testing.T) {
	// 1,000,000 encodes as c0 84 3d — verified against real git output
	// (a delta program for a 1,000,000-byte base and result).
	v, pos, err := deltaVarint([]byte{0xc0, 0x84, 0x3d}, 0)
	if err != nil || v != 1000000 || pos != 3 {
		t.Errorf("deltaVarint(c0 84 3d) = %d, %d, %v; want 1000000, 3, nil", v, pos, err)
	}
	// Two varints back to back (src then dst).
	b := appendVarint(nil, 1000)
	b = appendVarint(b, 2000)
	src, pos, err := deltaVarint(b, 0)
	if err != nil || src != 1000 {
		t.Fatalf("src = %d, %v", src, err)
	}
	dst, _, err := deltaVarint(b, pos)
	if err != nil || dst != 2000 {
		t.Errorf("dst = %d, %v; want 2000", dst, err)
	}
	// Truncated and overflowing varints are rejected.
	if _, _, err := deltaVarint([]byte{0x80}, 0); err == nil {
		t.Error("truncated varint accepted")
	}
	if _, _, err := deltaVarint(bytes.Repeat([]byte{0xff}, 10), 0); err == nil {
		t.Error("overflowing varint accepted")
	}
}

func TestDeltaResultSize(t *testing.T) {
	program := testDeltaProgram(1000, 2000)
	lines := testEncode85Lines(testDeflate(t, program))
	got, err := deltaResultSize(lines)
	if err != nil {
		t.Fatalf("deltaResultSize: %v", err)
	}
	if got != 2000 {
		t.Errorf("deltaResultSize = %d, want 2000 (dst_size)", got)
	}

	// Multi-line program: only the first lines are decoded, but the
	// varints are still read correctly. Pad with random (incompressible)
	// bytes so the deflated payload actually spans multiple lines.
	big := testDeltaProgram(1<<20, 3<<20)
	pad := make([]byte, 9000)
	if _, err := rand.Read(pad); err != nil {
		t.Fatal(err)
	}
	big = append(big, pad...)
	lines = testEncode85Lines(testDeflate(t, big))
	if len(lines) < 2 {
		t.Fatalf("expected a multi-line payload, got %d line(s)", len(lines))
	}
	got, err = deltaResultSize(lines)
	if err != nil || got != 3<<20 {
		t.Errorf("multi-line deltaResultSize = %d, %v; want %d", got, err, 3<<20)
	}

	// Error cases.
	if _, err := deltaResultSize(nil); err == nil {
		t.Error("empty payload accepted")
	}
	if _, err := deltaResultSize(testEncode85Lines([]byte("not zlib data at all"))); err == nil {
		t.Error("non-zlib payload accepted")
	}
	truncated := testEncode85Lines(testDeflate(t, []byte{0x80})) // varint never terminates
	if _, err := deltaResultSize(truncated); err == nil {
		t.Error("truncated varint accepted")
	}
}

func TestParseBinaryPayload(t *testing.T) {
	// Forward + reverse literal blocks (the shape real git emits).
	lines := []string{"literal 0", "HcmV?d00001", "", "literal 0", "HcmV?d00001", ""}
	rs, ps, rrs, rps, consumed, err := parseBinaryPayload(lines)
	if err != nil {
		t.Fatalf("parseBinaryPayload: %v", err)
	}
	if rs != 0 || ps != 0 {
		t.Errorf("resultSize=%d programSize=%d, want 0, 0", rs, ps)
	}
	if consumed != len(lines) {
		t.Errorf("consumed = %d, want %d", consumed, len(lines))
	}
	if rrs != 0 || rps != 0 {
		t.Errorf("revResultSize=%d revProgramSize=%d, want 0, 0", rrs, rps)
	}

	// No reverse block: reverse sizes stay at the -1 sentinel.
	_, _, rrs2, rps2, _, err := parseBinaryPayload([]string{"literal 7", "HcmV?d00001"})
	if err != nil {
		t.Fatalf("single block: %v", err)
	}
	if rrs2 != -1 || rps2 != -1 {
		t.Errorf("no reverse block: revResultSize=%d revProgramSize=%d, want -1, -1", rrs2, rps2)
	}

	// Reverse delta block: program size from the declared header, result
	// size from the dst_size varint (the pre-image size).
	revProgram := testDeltaProgram(900, 12345)
	revDeltaLines := []string{"literal 0", "HcmV?d00001", "", "delta " + strconv.Itoa(len(revProgram))}
	revDeltaLines = append(revDeltaLines, testEncode85Lines(testDeflate(t, revProgram))...)
	_, _, rrs3, rps3, _, err := parseBinaryPayload(revDeltaLines)
	if err != nil {
		t.Fatalf("reverse delta: %v", err)
	}
	if rrs3 != 12345 {
		t.Errorf("reverse delta revResultSize = %d, want 12345", rrs3)
	}
	if rps3 != int64(len(revProgram)) {
		t.Errorf("reverse delta revProgramSize = %d, want %d", rps3, len(revProgram))
	}

	// Forward delta block: result size comes from the dst_size varint,
	// program size from the declared header.
	program := testDeltaProgram(500, 54321)
	deltaLines := append([]string{"delta " + strconv.Itoa(len(program))}, testEncode85Lines(testDeflate(t, program))...)
	rs, ps, _, _, _, err = parseBinaryPayload(deltaLines)
	if err != nil {
		t.Fatalf("delta parseBinaryPayload: %v", err)
	}
	if rs != 54321 {
		t.Errorf("delta resultSize = %d, want 54321", rs)
	}
	if ps != int64(len(program)) {
		t.Errorf("delta programSize = %d, want %d", ps, len(program))
	}

	// Literal result size comes straight from the header.
	rs, _, _, _, _, err = parseBinaryPayload([]string{"literal 12345", "HcmV?d00001"})
	if err != nil || rs != 12345 {
		t.Errorf("literal resultSize = %d, %v; want 12345", rs, err)
	}

	// Parsing stops at the format-patch signature, leaving it unconsumed.
	withSig := []string{"literal 0", "HcmV?d00001", "", "-- ", "2.56.1.windows.2"}
	_, _, _, _, consumed, err = parseBinaryPayload(withSig)
	if err != nil {
		t.Fatalf("signature stop: %v", err)
	}
	if consumed != 3 || withSig[consumed] != "-- " {
		t.Errorf("consumed = %d, want 3 (signature left unconsumed)", consumed)
	}
}

func TestParseBinaryPayloadRejections(t *testing.T) {
	program := testDeltaProgram(1, 2)
	goodDelta := append([]string{"delta " + strconv.Itoa(len(program))}, testEncode85Lines(testDeflate(t, program))...)
	cases := []struct {
		name  string
		lines []string
		want  string
	}{
		{"no blocks", []string{"", ""}, "no payload blocks"},
		{"unexpected line", []string{"index abc..def"}, "unexpected line"},
		{"malformed header", []string{"literal abc", "HcmV?d00001"}, "malformed binary block header"},
		{"unknown header kind", []string{"patch 5", "HcmV?d00001"}, "unexpected line"},
		{"block without payload", []string{"literal 5"}, "no payload lines"},
		{"bad payload line", []string{"literal 5", "HcmV?d0000,"}, "invalid base85 char"},
		{"three blocks", []string{"literal 0", "HcmV?d00001", "", "literal 0", "HcmV?d00001", "", "literal 0", "HcmV?d00001"}, "too many binary payload blocks"},
		{"delta not zlib", []string{"delta 10", testEncode85Lines([]byte("not zlib"))[0]}, "not zlib data"},
		{"delta truncated varint", append([]string{"delta 2"}, testEncode85Lines(testDeflate(t, []byte{0x80}))...), "src_size"},
		{"good delta still parses", goodDelta, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, _, _, _, err := parseBinaryPayload(tc.lines)
			if tc.want == "" {
				if err != nil {
					t.Errorf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want containing %q", err, tc.want)
			}
		})
	}
}

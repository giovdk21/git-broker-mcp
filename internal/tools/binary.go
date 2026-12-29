package tools

import (
	"bytes"
	"compress/zlib"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// Decoding of git binary patch payloads, used to determine the RESULT size
// of a binary section before git apply runs. A small compressed binary
// patch can inflate on apply (payloads are zlib-deflated and delta-encoded),
// so the compressed patch caps in apply.go do not bound what lands on disk;
// the caps enforced from these sizes do.
//
// Format (verified against git's base85.c and real `git format-patch
// --binary` output):
//   - A "GIT binary patch" section carries one or two payload blocks: the
//     forward block (the one applied) and optionally the reverse block
//     (only used by `git apply -R`, which the broker never runs). Each
//     block is a header line, payload lines, then a blank separator.
//   - Header "literal <N>": N is the exact inflated size — the result file
//     size. git verifies the inflated payload against N when applying.
//   - Header "delta <N>": N is the inflated delta-PROGRAM size, not the
//     result. The program begins with two varints (src_size, dst_size);
//     dst_size is the result file size. The broker reads it by inflating
//     only the first payload lines (bounded), never the whole program.
//   - Each payload line: one length char ('A'-'Z' = 1-26 decoded bytes,
//     'a'-'z' = 27-52) followed by ceil(bytes/4)*5 base85 chars. Digits
//     are MSB-first, bytes big-endian; git's encoder always emits 5 chars
//     per group and the decoder emits exactly the length char's byte
//     count, truncating the final group of a line.

// base85Alphabet is git's base85 alphabet (base85.c en85).
const base85Alphabet = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz!#$%&()*+-;<=>?@^_`{|}~"

// base85ChunkBytes is git's BASE85_CHUNK_SIZE: max decoded bytes per line.
const base85ChunkBytes = 52

var base85Rev [256]int

func init() {
	for i := range base85Rev {
		base85Rev[i] = -1
	}
	for i := 0; i < len(base85Alphabet); i++ {
		base85Rev[base85Alphabet[i]] = i
	}
}

// base85LineBytes returns the decoded byte count declared by a payload
// line's length char ('A'-'Z' = 1-26, 'a'-'z' = 27-52).
func base85LineBytes(line string) (int, error) {
	if line == "" {
		return 0, fmt.Errorf("empty base85 payload line")
	}
	c := line[0]
	switch {
	case c >= 'A' && c <= 'Z':
		return int(c-'A') + 1, nil
	case c >= 'a' && c <= 'z':
		return int(c-'a') + 27, nil
	}
	return 0, fmt.Errorf("invalid base85 length char %q", string(c))
}

// base85GroupAcc accumulates one 5-char group into a 32-bit value,
// mirroring git's decode_85 including its overflow check.
func base85GroupAcc(group string) (uint32, error) {
	var acc uint64
	for i := 0; i < 5; i++ {
		d := base85Rev[group[i]]
		if d < 0 {
			return 0, fmt.Errorf("invalid base85 char %q", string(group[i]))
		}
		acc = acc*85 + uint64(d)
	}
	if acc > 0xffffffff {
		return 0, fmt.Errorf("base85 group %q overflows 32 bits", group)
	}
	return uint32(acc), nil
}

// validateBase85Line checks one payload line's structure without
// allocating the decoded output: length char, char count, alphabet, and
// per-group overflow.
func validateBase85Line(line string) error {
	n, err := base85LineBytes(line)
	if err != nil {
		return err
	}
	payload := line[1:]
	if want := (n + 3) / 4 * 5; len(payload) != want {
		return fmt.Errorf("base85 line declares %d bytes (%d chars) but carries %d chars", n, want, len(payload))
	}
	for i := 0; i < len(payload); i += 5 {
		if _, err := base85GroupAcc(payload[i : i+5]); err != nil {
			return err
		}
	}
	return nil
}

// decodeBase85Line decodes one payload line into exactly the declared
// number of bytes (the final group is truncated, mirroring git's
// decode_85, which is driven by the length char's byte count).
func decodeBase85Line(line string) ([]byte, error) {
	if err := validateBase85Line(line); err != nil {
		return nil, err
	}
	n, _ := base85LineBytes(line)
	payload := line[1:]
	out := make([]byte, 0, n)
	for i := 0; i < len(payload); i += 5 {
		acc, _ := base85GroupAcc(payload[i : i+5]) // validated above
		b := [4]byte{byte(acc >> 24), byte(acc >> 16), byte(acc >> 8), byte(acc)}
		remaining := n - len(out)
		if remaining > 4 {
			remaining = 4
		}
		out = append(out, b[:remaining]...)
	}
	return out, nil
}

// validateBase85Lines structure-checks payload lines without inflating
// anything.
func validateBase85Lines(lines []string) error {
	for _, line := range lines {
		if err := validateBase85Line(line); err != nil {
			return err
		}
	}
	return nil
}

// deltaVarint reads one git delta-format varint (7 bits per byte, MSB
// continuation) from b at pos, returning the value and the new position.
func deltaVarint(b []byte, pos int) (uint64, int, error) {
	var val uint64
	var shift uint
	for {
		if pos >= len(b) {
			return 0, pos, fmt.Errorf("truncated delta varint")
		}
		c := b[pos]
		pos++
		val |= uint64(c&0x7f) << shift
		shift += 7
		if c&0x80 == 0 {
			return val, pos, nil
		}
		if shift > 63 {
			return 0, pos, fmt.Errorf("delta varint overflows 64 bits")
		}
	}
}

// Bounds for reading a delta program's header varints: they sit at the
// very start of the inflated program, so only the first payload lines are
// ever decoded and inflated — never the whole program.
const (
	deltaHeaderMaxDeflated = 8 << 10  // payload bytes decoded to find the varints
	deltaHeaderMaxInflated = 64 << 10 // inflation cap while reading them
)

// deltaResultSize returns the result file size of a forward delta block
// by inflating just enough of the program to read its src/dst varints
// (dst_size is the result size). Payload lines must already be
// structure-validated.
func deltaResultSize(payload []string) (int64, error) {
	var deflated bytes.Buffer
	for _, line := range payload {
		if deflated.Len() >= deltaHeaderMaxDeflated {
			break
		}
		b, err := decodeBase85Line(line)
		if err != nil {
			return 0, err
		}
		deflated.Write(b)
	}
	if deflated.Len() == 0 {
		return 0, fmt.Errorf("delta block has no payload")
	}
	zr, err := zlib.NewReader(bytes.NewReader(deflated.Bytes()))
	if err != nil {
		return 0, fmt.Errorf("delta payload is not zlib data: %v", err)
	}
	defer zr.Close()
	// A truncated stream (we decoded only a prefix) surfaces as
	// io.ErrUnexpectedEOF with the bytes read so far — fine, the varints
	// are at the very start.
	inflated, err := io.ReadAll(io.LimitReader(zr, deltaHeaderMaxInflated))
	if err != nil && err != io.ErrUnexpectedEOF {
		return 0, fmt.Errorf("inflate delta header: %v", err)
	}
	if len(inflated) == 0 {
		return 0, fmt.Errorf("delta program inflated to zero bytes")
	}
	_, pos, err := deltaVarint(inflated, 0) // src_size
	if err != nil {
		return 0, fmt.Errorf("delta src_size: %v", err)
	}
	dst, _, err := deltaVarint(inflated, pos) // dst_size = result size
	if err != nil {
		return 0, fmt.Errorf("delta dst_size: %v", err)
	}
	v := int64(dst)
	if v < 0 {
		return 0, fmt.Errorf("delta dst_size %d overflows int64", dst)
	}
	return v, nil
}

// binaryBlockHeader parses a "literal <N>" / "delta <N>" block header.
// ok is false when the line is not a block header at all (payload lines
// can never contain a space, so they never parse as headers).
func binaryBlockHeader(line string) (kind string, n uint64, ok bool, err error) {
	fields := strings.Fields(line)
	if len(fields) != 2 || (fields[0] != "literal" && fields[0] != "delta") {
		return "", 0, false, nil
	}
	n, err = strconv.ParseUint(fields[1], 10, 64)
	if err != nil {
		return "", 0, false, fmt.Errorf("malformed binary block header %q", line)
	}
	return fields[0], n, true, nil
}

// parseBinaryPayload parses the payload blocks following a "GIT binary
// patch" line. It returns the FORWARD block's result size (the file size
// that lands on disk when the section is applied) and declared program
// size, then the REVERSE block's declared result and program sizes (-1
// when the section has no reverse block), plus the number of lines
// consumed. The reverse block (git apply -R only, which the broker never
// runs) is structure-validated and never inflated here; its declared sizes
// are returned so the caller can cap them like the forward sizes — a lying
// reverse header must not be able to drive unbounded inflation inside
// git apply. Parsing stops at the format-patch signature line "-- " (left
// unconsumed for the section parser) or at the end of the section.
// Anything unparseable is rejected fail-closed.
func parseBinaryPayload(lines []string) (resultSize, programSize, revResultSize, revProgramSize int64, consumed int, err error) {
	resultSize, programSize = -1, -1
	revResultSize, revProgramSize = -1, -1
	i, block := 0, 0
	for i < len(lines) {
		line := lines[i]
		if line == "" {
			i++
			continue
		}
		if line == "-- " {
			break // format-patch signature; left for the section parser
		}
		kind, n, ok, herr := binaryBlockHeader(line)
		if herr != nil {
			return 0, 0, 0, 0, 0, herr
		}
		if !ok {
			return 0, 0, 0, 0, 0, fmt.Errorf("unexpected line %q in binary payload", line)
		}
		if block >= 2 {
			return 0, 0, 0, 0, 0, fmt.Errorf("too many binary payload blocks (want at most forward + reverse)")
		}
		// Collect this block's payload lines: up to the blank separator,
		// the signature, the next block header, or end of section.
		j := i + 1
		var payload []string
		for j < len(lines) && lines[j] != "" && lines[j] != "-- " {
			if _, _, ok, _ := binaryBlockHeader(lines[j]); ok {
				break
			}
			payload = append(payload, lines[j])
			j++
		}
		if len(payload) == 0 {
			return 0, 0, 0, 0, 0, fmt.Errorf("binary block %q has no payload lines", line)
		}
		if err := validateBase85Lines(payload); err != nil {
			return 0, 0, 0, 0, 0, fmt.Errorf("binary block %q payload: %v", line, err)
		}
		v := int64(n)
		if v < 0 {
			return 0, 0, 0, 0, 0, fmt.Errorf("binary block size %d overflows int64", n)
		}
		if block == 0 {
			// Forward block: determine the result size.
			switch kind {
			case "literal":
				// N is the exact inflated (result) size; git verifies the
				// payload against it at apply time. The payload itself is
				// never inflated here — that inflation is the bomb being
				// capped.
				resultSize = v
				programSize = 0
			case "delta":
				programSize = v
				rs, rerr := deltaResultSize(payload)
				if rerr != nil {
					return 0, 0, 0, 0, 0, fmt.Errorf("delta block: %v", rerr)
				}
				resultSize = rs
			}
		} else {
			// Reverse block: capture the declared sizes so the caller
			// can cap them like the forward sizes. The payload itself is
			// never inflated here.
			switch kind {
			case "literal":
				revResultSize = v
				revProgramSize = 0
			case "delta":
				revProgramSize = v
				rs, rerr := deltaResultSize(payload)
				if rerr != nil {
					return 0, 0, 0, 0, 0, fmt.Errorf("delta block: %v", rerr)
				}
				revResultSize = rs
			}
		}
		block++
		i = j
	}
	if block == 0 {
		return 0, 0, 0, 0, 0, fmt.Errorf("GIT binary patch with no payload blocks")
	}
	return resultSize, programSize, revResultSize, revProgramSize, i, nil
}

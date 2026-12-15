package transforms

// One-level base64 second-look scanning for standalone (including line-wrapped) and embedded
// base64 payloads. Strictly linear per value and never recursive, so work stays O(len(value)).

import (
	"bytes"
	"cmp"
	"encoding/base64"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/QuesmaOrg/quesma-shipper/internal/transforms/packs"
)

// base64MinLength is the floor below which a speculative decode is not worth it: 28 base64 chars
// covers a 20-byte secret (e.g. an AWS access key ID) while staying above 20-char random words.
const (
	base64MinLength      = 28
	base64WrapMinLineLen = 40
	base64HeadEncodedLen = 48
)

const (
	b64Upper uint8 = 1 << iota
	b64Lower
	b64Digit
	b64NonHex
	b64Std
	b64URL
)

var b64Class = func() [256]uint8 {
	var t [256]uint8
	for c := byte('A'); c <= 'Z'; c++ {
		t[c] = b64Upper
		if c > 'F' {
			t[c] |= b64NonHex
		}
	}
	for c := byte('a'); c <= 'z'; c++ {
		t[c] = b64Lower
		if c > 'f' {
			t[c] |= b64NonHex
		}
	}
	for c := byte('0'); c <= '9'; c++ {
		t[c] = b64Digit
	}
	t['+'] = b64Std | b64NonHex
	t['/'] = b64Std | b64NonHex
	t['-'] = b64URL | b64NonHex
	t['_'] = b64URL | b64NonHex
	return t
}()

func b64WorthDecoding(flags uint8, totalLen, padLen int, first byte) bool {
	if !b64Decodable(flags, totalLen, padLen) {
		return false
	}
	// Pure hex or lowercase snake/kebab identifiers cannot decode to ASCII secrets.
	if flags&b64NonHex == 0 || flags&(b64Upper|b64Digit) == 0 {
		return false
	}
	// First base64 byte in + / - _ produces decoded byte >= 0xF8 (never valid UTF-8).
	if b64Class[first]&(b64Std|b64URL) != 0 {
		return false
	}
	return true
}

// b64Decodable is the part of b64WorthDecoding every decoder would refuse anyway: no guess about
// what the payload holds.
func b64Decodable(flags uint8, totalLen, padLen int) bool {
	if totalLen < base64MinLength || totalLen%4 == 1 {
		return false
	}
	if padLen > 0 && totalLen%4 != 0 {
		return false
	}
	return flags&b64Std == 0 || flags&b64URL == 0
}

func b64Encoding(flags uint8, padLen int) *base64.Encoding {
	if flags&b64URL != 0 {
		if padLen > 0 {
			return base64.URLEncoding
		}
		return base64.RawURLEncoding
	}
	if padLen > 0 {
		return base64.StdEncoding
	}
	return base64.RawStdEncoding
}

// b64HeadLooksText decodes up to 48 base64 characters on the stack to reject binary payloads
// (images, signatures, random tokens) before allocating a full decode buffer.
func b64HeadLooksText(enc *base64.Encoding, s string, hasWhitespace bool) bool {
	var raw [base64HeadEncodedLen]byte
	n := 0
	if !hasWhitespace {
		n = min(len(s), base64HeadEncodedLen)
		// Keep a 4-byte quantum when truncating so Raw/Std decoders never see a dangling tail.
		if n < len(s) {
			n &^= 3
		}
		copy(raw[:n], s[:n])
	} else {
		for i := 0; i < len(s) && n < base64HeadEncodedLen; i++ {
			c := s[i]
			if c == ' ' || c == '\t' || c == '\r' || c == '\n' {
				continue
			}
			raw[n] = c
			n++
		}
		if n == base64HeadEncodedLen {
			n &^= 3
		}
	}
	if n < 4 {
		return false
	}
	useEnc := enc
	if raw[n-1] != '=' {
		if enc == base64.StdEncoding {
			useEnc = base64.RawStdEncoding
		} else if enc == base64.URLEncoding {
			useEnc = base64.RawURLEncoding
		}
	}
	var dec [base64HeadEncodedLen]byte
	decLen, err := useEnc.Decode(dec[:], raw[:n])
	if err != nil || decLen == 0 {
		return false
	}
	sample := dec[:decLen]
	if n < len(s) {
		sample = trimTrailingPartialUTF8(sample)
	}
	return looksTextPayload(sample)
}

func looksTextPayload(b []byte) bool {
	return len(b) > 0 && bytes.IndexByte(b, 0) < 0 && utf8.Valid(b)
}

func trimTrailingPartialUTF8(b []byte) []byte {
	// A cut can split only the last rune, leaving its lead byte and up to two continuation bytes.
	// Find that rune's start within the last UTFMax bytes and drop it only if it is incomplete: a
	// complete 4-byte rune ending at the cut must stay, or utf8.Valid rejects the head.
	for i := len(b) - 1; i >= 0 && i >= len(b)-utf8.UTFMax; i-- {
		if utf8.RuneStart(b[i]) {
			if !utf8.FullRune(b[i:]) {
				return b[:i]
			}
			return b
		}
	}
	return b
}

// base64WholeHit checks whether trimmed value is a single base64 blob (possibly line-wrapped with
// \n or \r\n). It returns (ruleID, true) on a pattern hit, ("", true) when value was a clean whole
// base64 blob (avoiding redundant embedded scanning), and ("", false) otherwise.
func (s *Scrubber) base64WholeHit(value string, scan *packs.ValueScan) (string, bool) {
	trimmed := strings.TrimSpace(value)
	if len(trimmed) < base64MinLength {
		return "", false
	}
	var flags uint8
	dataLen, padLen := 0, 0
	for i := 0; i < len(trimmed); i++ {
		c := trimmed[i]
		if c == '\r' || c == '\n' {
			continue
		}
		if c == '=' {
			padLen++
			if padLen > 2 {
				return "", false
			}
			continue
		}
		if padLen > 0 {
			return "", false
		}
		cls := b64Class[c]
		if cls == 0 {
			return "", false
		}
		flags |= cls
		dataLen++
	}
	totalLen := dataLen + padLen
	if totalLen < base64MinLength {
		return "", false
	}
	// No text gates here, unlike appendBase64Spans: a whole value is decoded once, so they save
	// nothing, and a token framed by binary bytes (a NUL, a protobuf length, a gzip header) is
	// still a token.
	if !b64Decodable(flags, totalLen, padLen) {
		return "", true
	}
	decoded, err := b64Encoding(flags, padLen).DecodeString(trimmed)
	if err != nil || len(decoded) == 0 {
		return "", true
	}
	if id, hit := s.matchDecodedPattern(string(decoded), scan); hit {
		return id, true
	}
	return "", true
}

// appendBase64Spans scans value once for embedded single-line and line-wrapped base64 payloads,
// appending a pattern span for each payload whose one-level decode matches a compiled rule.
func (s *Scrubber) appendBase64Spans(dst []Span, value string, escapes escapeIndex, scan *packs.ValueScan) []Span {
	n := len(value)
	var cleanBuf, decBuf []byte
	covered := newSpanCoverage(dst)
	for i := 0; i < n; {
		if b64Class[value[i]] == 0 {
			i++
			continue
		}
		if !escapes.empty() && hasBit(escapes.splits, i) {
			i++
			continue
		}
		start := i
		var flags uint8
		first := value[i]
		for i < n && b64Class[value[i]] != 0 {
			flags |= b64Class[value[i]]
			i++
		}
		dataEnd := i
		dataLen := dataEnd - start
		padLen := 0
		if i < n && value[i] == '=' {
			p := i
			for p < n && value[p] == '=' && p-i < 3 {
				p++
			}
			// Only trailing = not followed by base64 data counts as padding; otherwise '=' is a separator (e.g. KEY=BASE64).
			if p-i <= 2 && (p == n || (b64Class[value[p]] == 0 && value[p] != '=')) {
				padLen = p - i
				i = p
			}
		}
		end := i
		hasWhitespace := false

		// Coalesce consecutive wrapped base64 lines (e.g. 64/76-col output or YAML block scalars).
		if padLen == 0 && dataLen >= base64WrapMinLineLen && dataLen%4 == 0 && end < n && (value[end] == '\n' || value[end] == '\r') {
			if indent, ok := lineLeadingIndent(value, start); ok {
				lineLen := dataLen
				for {
					nextLine, ok := afterLineBreak(value, end)
					if !ok || !strings.HasPrefix(value[nextLine:], indent) {
						break
					}
					cStart := nextLine + len(indent)
					if cStart >= n || b64Class[value[cStart]] == 0 {
						break
					}
					cFlags := flags
					j := cStart
					for j < n && b64Class[value[j]] != 0 {
						cFlags |= b64Class[value[j]]
						j++
					}
					if cFlags&b64Std != 0 && cFlags&b64URL != 0 {
						break
					}
					cDataLen := j - cStart
					cPad := 0
					for j < n && value[j] == '=' && cPad < 3 {
						cPad++
						j++
					}
					if cPad > 2 || (j < n && value[j] != '\n' && value[j] != '\r') {
						break
					}
					flags = cFlags
					dataLen += cDataLen
					padLen = cPad
					end = j
					hasWhitespace = true
					if cPad > 0 || cDataLen < lineLen {
						break
					}
				}
				i = end
			}
		}

		totalLen := dataLen + padLen
		if !b64WorthDecoding(flags, totalLen, padLen, first) {
			continue
		}
		if covered.covers(start, end) {
			continue
		}
		enc := b64Encoding(flags, padLen)
		segment := value[start:end]
		if !b64HeadLooksText(enc, segment, hasWhitespace) {
			continue
		}
		if hasWhitespace {
			cleanBuf = stripBase64Whitespace(cleanBuf[:0], segment)
		} else {
			cleanBuf = append(cleanBuf[:0], segment...)
		}
		need := enc.DecodedLen(len(cleanBuf))
		if cap(decBuf) < need {
			decBuf = make([]byte, need)
		}
		decLen, err := enc.Decode(decBuf[:need], cleanBuf)
		if err != nil || !looksTextPayload(decBuf[:decLen]) {
			continue
		}
		if id, hit := s.matchDecodedPattern(string(decBuf[:decLen]), scan); hit {
			sStart, sEnd := start, end
			if !escapes.empty() {
				sStart, sEnd = escapes.snap(sStart, sEnd)
			}
			dst = append(dst, Span{Start: sStart, End: sEnd, RuleID: id})
			covered.add(dst[len(dst)-1])
		}
	}
	return dst
}

func (s *Scrubber) matchDecodedPattern(text string, scan *packs.ValueScan) (string, bool) {
	seen := s.prefilter.Scan(text)
	scan.Reset(text)
	for _, p := range s.patterns {
		if !seen.Has(p.gate) {
			continue
		}
		if found := p.m.MatchScannedIn(text, scan); len(found) > 0 {
			return found[0].RuleID, true
		}
	}
	return "", false
}

func lineLeadingIndent(s string, pos int) (string, bool) {
	lineStart := pos
	for lineStart > 0 && s[lineStart-1] != '\n' {
		c := s[lineStart-1]
		if c != ' ' && c != '\t' {
			return "", false
		}
		lineStart--
	}
	return s[lineStart:pos], true
}

func afterLineBreak(s string, pos int) (int, bool) {
	if pos < len(s) && s[pos] == '\r' {
		pos++
	}
	if pos < len(s) && s[pos] == '\n' {
		return pos + 1, true
	}
	return 0, false
}

func stripBase64Whitespace(dst []byte, s string) []byte {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' {
			continue
		}
		dst = append(dst, c)
	}
	return dst
}

// spanCoverage answers "is [start,end) inside one span?" for tokens visited in increasing start
// order, in amortized constant time. A linear scan per token cost tokens × spans, which a log with
// a pattern hit on every line turns quadratic: 4 MiB took about 26 s.
type spanCoverage struct {
	sorted []Span // by Start
	next   int    // first span in sorted not yet folded into maxEnd
	maxEnd int    // greatest End among spans whose Start is at or before the last start asked
}

func newSpanCoverage(spans []Span) *spanCoverage {
	c := &spanCoverage{maxEnd: -1}
	if len(spans) > 0 {
		c.sorted = slices.Clone(spans)
		slices.SortFunc(c.sorted, func(a, b Span) int { return cmp.Compare(a.Start, b.Start) })
	}
	return c
}

// covers reports whether some span with Start <= start has End >= end. start must not decrease
// between calls.
func (c *spanCoverage) covers(start, end int) bool {
	for c.next < len(c.sorted) && c.sorted[c.next].Start <= start {
		c.maxEnd = max(c.maxEnd, c.sorted[c.next].End)
		c.next++
	}
	return c.maxEnd >= end
}

// add records a span found at the current token, whose Start is at or before every later start.
func (c *spanCoverage) add(sp Span) {
	c.maxEnd = max(c.maxEnd, sp.End)
}

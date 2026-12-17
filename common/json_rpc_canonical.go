package common

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/erpc/erpc/util"
)

const (
	maxCanonicalJSONDepth = 10000
	maxPooledFieldCap     = 4096
)

var errInvalidCanonicalJSON = errors.New("invalid JSON in canonical hash")

// ignoreNode is a compiled tree of dot-separated ignoreFields paths.
// Wildcards ("*") are pre-merged into sibling explicit children at build time
// so object-key matching needs a single map lookup with no shadowing bugs.
type ignoreNode struct {
	dropAll  bool
	children map[string]*ignoreNode
	wildcard *ignoreNode
}

func compileIgnoreTree(paths []string) *ignoreNode {
	if len(paths) == 0 {
		return nil
	}
	root := &ignoreNode{}
	for _, p := range paths {
		if p == "" {
			continue
		}
		parts := strings.Split(p, ".")
		cur := root
		for i, part := range parts {
			if cur.dropAll {
				// A broader prefix path already subsumes this extension.
				break
			}
			isLeaf := i == len(parts)-1
			if part == "*" {
				if isLeaf {
					cur.wildcard = &ignoreNode{dropAll: true}
					break
				}
				if cur.wildcard == nil {
					cur.wildcard = &ignoreNode{}
				}
				cur = cur.wildcard
				continue
			}
			if cur.children == nil {
				cur.children = make(map[string]*ignoreNode, 2)
			}
			if isLeaf {
				cur.children[part] = &ignoreNode{dropAll: true}
				break
			}
			next := cur.children[part]
			if next == nil {
				next = &ignoreNode{}
				cur.children[part] = next
			}
			cur = next
		}
	}
	propagateIgnoreWildcards(root)
	return root
}

func propagateIgnoreWildcards(n *ignoreNode) {
	if n == nil || n.dropAll {
		return
	}
	if n.wildcard != nil {
		propagateIgnoreWildcards(n.wildcard)
		for k, child := range n.children {
			n.children[k] = mergeIgnoreNodes(child, n.wildcard)
		}
	}
	for _, child := range n.children {
		propagateIgnoreWildcards(child)
	}
}

func mergeIgnoreNodes(a, b *ignoreNode) *ignoreNode {
	if a == nil {
		return b
	}
	if b == nil {
		return a
	}
	if a.dropAll || b.dropAll {
		return &ignoreNode{dropAll: true}
	}
	out := &ignoreNode{
		wildcard: mergeIgnoreNodes(a.wildcard, b.wildcard),
	}
	if len(a.children) > 0 || len(b.children) > 0 {
		out.children = make(map[string]*ignoreNode, len(a.children)+len(b.children))
		for k, v := range a.children {
			out.children[k] = v
		}
		for k, v := range b.children {
			if existing, ok := out.children[k]; ok {
				out.children[k] = mergeIgnoreNodes(existing, v)
			} else {
				out.children[k] = v
			}
		}
	}
	return out
}

func (n *ignoreNode) childForObjectKey(rawKey []byte, decodedKey string, hasEscape bool) *ignoreNode {
	if n == nil {
		return nil
	}
	if n.dropAll {
		return n
	}
	if len(n.children) > 0 {
		if hasEscape {
			if c, ok := n.children[decodedKey]; ok {
				return c
			}
		} else if c, ok := n.children[string(rawKey)]; ok {
			return c
		}
	}
	return n.wildcard
}

func (n *ignoreNode) childForArrayElement() *ignoreNode {
	if n == nil || n.wildcard == nil || n.wildcard.dropAll {
		return nil
	}
	return n.wildcard
}

type canonicalField struct {
	keyStart     int // index of first byte inside quotes
	keyEnd       int // index of closing quote
	keyHasEscape bool
	decodedKey   string
	valStart     int
	valEnd       int
	nonEmpty     bool
	childIgnore  *ignoreNode
}

type canonicalCheckField struct {
	keyStart     int
	keyEnd       int
	keyHasEscape bool
	decodedKey   string
	nonEmpty     bool
}

type canonicalByteScanner struct {
	data        []byte
	cw          canonicalHasher
	fields      []canonicalField
	checkFields []canonicalCheckField
}

var canonicalScannerPool = sync.Pool{
	New: func() any {
		return &canonicalByteScanner{
			fields:      make([]canonicalField, 0, 64),
			checkFields: make([]canonicalCheckField, 0, 64),
		}
	},
}

func borrowCanonicalScanner(data []byte) *canonicalByteScanner {
	s := canonicalScannerPool.Get().(*canonicalByteScanner)
	s.data = data
	s.fields = s.fields[:0]
	s.checkFields = s.checkFields[:0]
	s.cw = canonicalHasher{}
	return s
}

func returnCanonicalScanner(s *canonicalByteScanner) {
	if s == nil {
		return
	}
	s.data = nil
	s.cw = canonicalHasher{}
	// Clear pointer/string references in used backing capacity before pooling.
	clear(s.fields[:cap(s.fields)])
	clear(s.checkFields[:cap(s.checkFields)])
	if cap(s.fields) > maxPooledFieldCap {
		s.fields = make([]canonicalField, 0, 64)
	} else {
		s.fields = s.fields[:0]
	}
	if cap(s.checkFields) > maxPooledFieldCap {
		s.checkFields = make([]canonicalCheckField, 0, 64)
	} else {
		s.checkFields = s.checkFields[:0]
	}
	canonicalScannerPool.Put(s)
}

// canonicalHashJSONBytes computes the canonical SHA-256 hex digest directly
// from raw JSON bytes without unmarshaling into intermediate Go maps/slices.
// It matches canonicalizeRootTo (+ removeFieldsByPaths) bit-for-bit.
func canonicalHashJSONBytes(raw []byte, normalizeRootQuantity bool, ignoreFields []string) (string, error) {
	ign := compileIgnoreTree(ignoreFields)
	s := borrowCanonicalScanner(raw)
	defer returnCanonicalScanner(s)

	h := sha256.New()
	s.cw.w = h

	pos := skipWS(raw, 0)
	if pos >= len(raw) {
		return "", errInvalidCanonicalJSON
	}

	var err error
	if !normalizeRootQuantity && raw[pos] == '"' {
		pos, err = s.emitString(pos, true)
	} else {
		pos, err = s.emitValue(pos, ign, 0)
	}
	if err != nil {
		return "", err
	}

	pos = skipWS(raw, pos)
	if pos != len(raw) {
		return "", errInvalidCanonicalJSON
	}
	if err := s.cw.flush(); err != nil {
		return "", err
	}
	var sum [sha256.Size]byte
	return hex.EncodeToString(h.Sum(sum[:0])), nil
}

func skipWS(data []byte, pos int) int {
	n := len(data)
	for pos < n {
		switch data[pos] {
		case ' ', '\t', '\r', '\n':
			pos++
		default:
			return pos
		}
	}
	return pos
}

// scanString scans a JSON string starting at data[pos] == '"' and returns:
//   - end: index immediately after the closing '"'
//   - hasEscape: true if any backslash or non-ASCII byte appeared inside
func scanString(data []byte, pos int) (end int, hasEscape bool, err error) {
	n := len(data)
	if pos >= n || data[pos] != '"' {
		return 0, false, errInvalidCanonicalJSON
	}
	pos++
	for pos < n {
		c := data[pos]
		if c == '"' {
			return pos + 1, hasEscape, nil
		}
		if c == '\\' {
			hasEscape = true
			pos++
			if pos >= n {
				return 0, false, errInvalidCanonicalJSON
			}
			switch data[pos] {
			case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
				pos++
			case 'u':
				if pos+4 >= n {
					return 0, false, errInvalidCanonicalJSON
				}
				for j := 1; j <= 4; j++ {
					if !isHexDigit(data[pos+j]) {
						return 0, false, errInvalidCanonicalJSON
					}
				}
				pos += 5
			default:
				return 0, false, errInvalidCanonicalJSON
			}
			continue
		}
		if c < 0x20 {
			return 0, false, errInvalidCanonicalJSON
		}
		if c >= 0x80 {
			hasEscape = true
		}
		pos++
	}
	return 0, false, errInvalidCanonicalJSON
}

func isHexDigit(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

// scanNumber validates an RFC 8259 JSON number starting at pos and returns
// its exclusive end index plus whether it is a simple canonical integer
// (no '.', 'e'/'E', not '-0', at most 15 digits so float64 is exact).
func scanNumber(data []byte, pos int) (end int, plainInt bool, err error) {
	n := len(data)
	start := pos
	if pos >= n {
		return 0, false, errInvalidCanonicalJSON
	}
	neg := false
	if data[pos] == '-' {
		neg = true
		pos++
		if pos >= n {
			return 0, false, errInvalidCanonicalJSON
		}
	}
	intStart := pos
	if data[pos] == '0' {
		pos++
	} else if data[pos] >= '1' && data[pos] <= '9' {
		pos++
		for pos < n && data[pos] >= '0' && data[pos] <= '9' {
			pos++
		}
	} else {
		return 0, false, errInvalidCanonicalJSON
	}
	intDigits := pos - intStart
	hasFracOrExp := false
	if pos < n && data[pos] == '.' {
		hasFracOrExp = true
		pos++
		if pos >= n || data[pos] < '0' || data[pos] > '9' {
			return 0, false, errInvalidCanonicalJSON
		}
		for pos < n && data[pos] >= '0' && data[pos] <= '9' {
			pos++
		}
	}
	if pos < n && (data[pos] == 'e' || data[pos] == 'E') {
		hasFracOrExp = true
		pos++
		if pos < n && (data[pos] == '+' || data[pos] == '-') {
			pos++
		}
		if pos >= n || data[pos] < '0' || data[pos] > '9' {
			return 0, false, errInvalidCanonicalJSON
		}
		for pos < n && data[pos] >= '0' && data[pos] <= '9' {
			pos++
		}
	}
	if pos == start {
		return 0, false, errInvalidCanonicalJSON
	}
	// "-0" is not a plain integer because float64(-0) formats differently or needs parity check.
	isPlain := !hasFracOrExp && intDigits <= 15 && !(neg && intDigits == 1 && data[intStart] == '0')
	return pos, isPlain, nil
}

func isZeroJSONNumber(raw []byte, plainInt bool) (bool, error) {
	if plainInt {
		return len(raw) == 1 && raw[0] == '0', nil
	}
	f, err := strconv.ParseFloat(util.B2Str(raw), 64)
	if err != nil || math.IsInf(f, 0) || math.IsNaN(f) {
		return false, errInvalidCanonicalJSON
	}
	return f == 0, nil
}

func isEmptyishPlainString(raw []byte) bool {
	if len(raw) == 0 {
		return true
	}
	// Matches isEmptyishValue: lowercase "0x" prefix with empty or all-'0' body.
	if len(raw) >= 2 && raw[0] == '0' && raw[1] == 'x' {
		for i := 2; i < len(raw); i++ {
			if raw[i] != '0' {
				return false
			}
		}
		return true
	}
	return false
}

func decodeJSONString(rawQuoted []byte) (string, error) {
	var s string
	if err := SonicCfg.Unmarshal(rawQuoted, &s); err != nil {
		return "", err
	}
	return s, nil
}

// skipValue advances past one syntactically valid JSON value without emitting.
func (s *canonicalByteScanner) skipValue(pos int, depth int) (int, error) {
	if depth > maxCanonicalJSONDepth {
		return 0, errInvalidCanonicalJSON
	}
	data := s.data
	pos = skipWS(data, pos)
	if pos >= len(data) {
		return 0, errInvalidCanonicalJSON
	}
	switch data[pos] {
	case '"':
		end, _, err := scanString(data, pos)
		return end, err
	case '{':
		pos = skipWS(data, pos+1)
		if pos >= len(data) {
			return 0, errInvalidCanonicalJSON
		}
		if data[pos] == '}' {
			return pos + 1, nil
		}
		for {
			endKey, _, err := scanString(data, pos)
			if err != nil {
				return 0, err
			}
			pos = skipWS(data, endKey)
			if pos >= len(data) || data[pos] != ':' {
				return 0, errInvalidCanonicalJSON
			}
			pos, err = s.skipValue(pos+1, depth+1)
			if err != nil {
				return 0, err
			}
			pos = skipWS(data, pos)
			if pos >= len(data) {
				return 0, errInvalidCanonicalJSON
			}
			if data[pos] == ',' {
				pos = skipWS(data, pos+1)
				continue
			}
			if data[pos] == '}' {
				return pos + 1, nil
			}
			return 0, errInvalidCanonicalJSON
		}
	case '[':
		pos = skipWS(data, pos+1)
		if pos >= len(data) {
			return 0, errInvalidCanonicalJSON
		}
		if data[pos] == ']' {
			return pos + 1, nil
		}
		for {
			var err error
			pos, err = s.skipValue(pos, depth+1)
			if err != nil {
				return 0, err
			}
			pos = skipWS(data, pos)
			if pos >= len(data) {
				return 0, errInvalidCanonicalJSON
			}
			if data[pos] == ',' {
				pos = skipWS(data, pos+1)
				continue
			}
			if data[pos] == ']' {
				return pos + 1, nil
			}
			return 0, errInvalidCanonicalJSON
		}
	case 't':
		if pos+4 <= len(data) && data[pos+1] == 'r' && data[pos+2] == 'u' && data[pos+3] == 'e' {
			return pos + 4, nil
		}
		return 0, errInvalidCanonicalJSON
	case 'f':
		if pos+5 <= len(data) && data[pos+1] == 'a' && data[pos+2] == 'l' && data[pos+3] == 's' && data[pos+4] == 'e' {
			return pos + 5, nil
		}
		return 0, errInvalidCanonicalJSON
	case 'n':
		if pos+4 <= len(data) && data[pos+1] == 'u' && data[pos+2] == 'l' && data[pos+3] == 'l' {
			return pos + 4, nil
		}
		return 0, errInvalidCanonicalJSON
	default:
		end, plainInt, err := scanNumber(data, pos)
		if err != nil {
			return 0, err
		}
		if !plainInt {
			if _, err := isZeroJSONNumber(data[pos:end], false); err != nil {
				return 0, err
			}
		}
		return end, nil
	}
}

// scanValueForObjectField scans one object-field value to find its end index
// AND determines whether it survives emptyish-field omission under ign.
func (s *canonicalByteScanner) scanValueForObjectField(pos int, ign *ignoreNode, depth int) (end int, nonEmpty bool, err error) {
	if depth > maxCanonicalJSONDepth {
		return 0, false, errInvalidCanonicalJSON
	}
	data := s.data
	pos = skipWS(data, pos)
	if pos >= len(data) {
		return 0, false, errInvalidCanonicalJSON
	}
	switch data[pos] {
	case '"':
		end, hasEscape, err := scanString(data, pos)
		if err != nil {
			return 0, false, err
		}
		if !hasEscape {
			return end, !isEmptyishPlainString(data[pos+1 : end-1]), nil
		}
		decoded, err := decodeJSONString(data[pos:end])
		if err != nil {
			return 0, false, err
		}
		return end, !isEmptyishValue(decoded), nil
	case 'n':
		if pos+4 <= len(data) && data[pos+1] == 'u' && data[pos+2] == 'l' && data[pos+3] == 'l' {
			return pos + 4, false, nil
		}
		return 0, false, errInvalidCanonicalJSON
	case 't':
		if pos+4 <= len(data) && data[pos+1] == 'r' && data[pos+2] == 'u' && data[pos+3] == 'e' {
			return pos + 4, true, nil
		}
		return 0, false, errInvalidCanonicalJSON
	case 'f':
		if pos+5 <= len(data) && data[pos+1] == 'a' && data[pos+2] == 'l' && data[pos+3] == 's' && data[pos+4] == 'e' {
			return pos + 5, true, nil
		}
		return 0, false, errInvalidCanonicalJSON
	case '[':
		p := skipWS(data, pos+1)
		if p >= len(data) {
			return 0, false, errInvalidCanonicalJSON
		}
		if data[p] == ']' {
			return p + 1, false, nil
		}
		// Any array with >= 1 element is non-empty (matching hasNonEmptyObjectField).
		end, err := s.skipValue(pos, depth)
		if err != nil {
			return 0, false, err
		}
		return end, true, nil
	case '{':
		return s.scanObjectNonEmpty(pos, ign, depth+1)
	default:
		end, plainInt, err := scanNumber(data, pos)
		if err != nil {
			return 0, false, err
		}
		isZero, err := isZeroJSONNumber(data[pos:end], plainInt)
		if err != nil {
			return 0, false, err
		}
		return end, !isZero, nil
	}
}

func (s *canonicalByteScanner) checkFieldKeyEqual(a, b canonicalCheckField) bool {
	if !a.keyHasEscape && !b.keyHasEscape {
		return bytes.Equal(s.data[a.keyStart:a.keyEnd], s.data[b.keyStart:b.keyEnd])
	}
	ka := a.decodedKey
	if !a.keyHasEscape {
		ka = util.B2Str(s.data[a.keyStart:a.keyEnd])
	}
	kb := b.decodedKey
	if !b.keyHasEscape {
		kb = util.B2Str(s.data[b.keyStart:b.keyEnd])
	}
	return ka == kb
}

// scanObjectNonEmpty scans a nested JSON object, reporting its end index and
// whether at least one surviving (non-ignored, last-duplicate-wins) field is non-empty.
func (s *canonicalByteScanner) scanObjectNonEmpty(pos int, ign *ignoreNode, depth int) (int, bool, error) {
	if depth > maxCanonicalJSONDepth {
		return 0, false, errInvalidCanonicalJSON
	}
	data := s.data
	pos = skipWS(data, pos+1)
	if pos >= len(data) {
		return 0, false, errInvalidCanonicalJSON
	}
	if data[pos] == '}' {
		return pos + 1, false, nil
	}

	base := len(s.checkFields)
	defer func() { s.checkFields = s.checkFields[:base] }()

	anyNonEmpty := false
	anyEmptyAfterNonEmpty := false

	for {
		keyQuoteStart := pos
		keyQuoteEnd, keyHasEscape, err := scanString(data, pos)
		if err != nil {
			return 0, false, err
		}
		keyStart := keyQuoteStart + 1
		keyEnd := keyQuoteEnd - 1
		var decodedKey string
		if keyHasEscape {
			decodedKey, err = decodeJSONString(data[keyQuoteStart:keyQuoteEnd])
			if err != nil {
				return 0, false, err
			}
		}

		pos = skipWS(data, keyQuoteEnd)
		if pos >= len(data) || data[pos] != ':' {
			return 0, false, errInvalidCanonicalJSON
		}
		valPos := skipWS(data, pos+1)

		childIgn := ign.childForObjectKey(data[keyStart:keyEnd], decodedKey, keyHasEscape)
		if childIgn != nil && childIgn.dropAll {
			endVal, err := s.skipValue(valPos, depth)
			if err != nil {
				return 0, false, err
			}
			pos = endVal
		} else {
			endVal, nonEmpty, err := s.scanValueForObjectField(valPos, childIgn, depth)
			if err != nil {
				return 0, false, err
			}
			pos = endVal
			if nonEmpty {
				anyNonEmpty = true
			} else if anyNonEmpty {
				anyEmptyAfterNonEmpty = true
			}
			s.checkFields = append(s.checkFields, canonicalCheckField{
				keyStart:     keyStart,
				keyEnd:       keyEnd,
				keyHasEscape: keyHasEscape,
				decodedKey:   decodedKey,
				nonEmpty:     nonEmpty,
			})
		}

		pos = skipWS(data, pos)
		if pos >= len(data) {
			return 0, false, errInvalidCanonicalJSON
		}
		if data[pos] == ',' {
			pos = skipWS(data, pos+1)
			continue
		}
		if data[pos] == '}' {
			endObj := pos + 1
			if !anyNonEmpty {
				return endObj, false, nil
			}
			if !anyEmptyAfterNonEmpty {
				return endObj, true, nil
			}
			// Rare case: an emptyish field appeared after a non-empty field.
			// Check whether at least one non-empty field is NOT overwritten by a later duplicate key.
			cf := s.checkFields[base:]
			if len(cf) > 32 {
				lastNonEmpty := make(map[string]bool, len(cf))
				for i := range cf {
					if cf[i].keyHasEscape {
						lastNonEmpty[cf[i].decodedKey] = cf[i].nonEmpty
					} else {
						lastNonEmpty[util.B2Str(s.data[cf[i].keyStart:cf[i].keyEnd])] = cf[i].nonEmpty
					}
				}
				for _, v := range lastNonEmpty {
					if v {
						return endObj, true, nil
					}
				}
				return endObj, false, nil
			}
			for i := 0; i < len(cf); i++ {
				if !cf[i].nonEmpty {
					continue
				}
				overwritten := false
				for j := i + 1; j < len(cf); j++ {
					if s.checkFieldKeyEqual(cf[i], cf[j]) {
						overwritten = true
						break
					}
				}
				if !overwritten {
					return endObj, true, nil
				}
			}
			return endObj, false, nil
		}
		return 0, false, errInvalidCanonicalJSON
	}
}

func (s *canonicalByteScanner) emitValue(pos int, ign *ignoreNode, depth int) (int, error) {
	if depth > maxCanonicalJSONDepth {
		return 0, errInvalidCanonicalJSON
	}
	data := s.data
	pos = skipWS(data, pos)
	if pos >= len(data) {
		return 0, errInvalidCanonicalJSON
	}
	switch data[pos] {
	case '{':
		return s.emitObject(pos, ign, depth+1)
	case '[':
		return s.emitArray(pos, ign, depth+1)
	case '"':
		return s.emitString(pos, false)
	case 't':
		if pos+4 <= len(data) && data[pos+1] == 'r' && data[pos+2] == 'u' && data[pos+3] == 'e' {
			s.cw.writeString("true")
			return pos + 4, s.cw.err
		}
		return 0, errInvalidCanonicalJSON
	case 'f':
		if pos+5 <= len(data) && data[pos+1] == 'a' && data[pos+2] == 'l' && data[pos+3] == 's' && data[pos+4] == 'e' {
			s.cw.writeString("false")
			return pos + 5, s.cw.err
		}
		return 0, errInvalidCanonicalJSON
	case 'n':
		if pos+4 <= len(data) && data[pos+1] == 'u' && data[pos+2] == 'l' && data[pos+3] == 'l' {
			s.cw.writeString("null")
			return pos + 4, s.cw.err
		}
		return 0, errInvalidCanonicalJSON
	default:
		return s.emitNumber(pos)
	}
}

func (s *canonicalByteScanner) emitString(pos int, preserveHexWidth bool) (int, error) {
	data := s.data
	end, hasEscape, err := scanString(data, pos)
	if err != nil {
		return 0, err
	}
	if !hasEscape {
		raw := data[pos+1 : end-1]
		if preserveHexWidth {
			if len(raw) >= 2 && raw[0] == '0' && (raw[1] == 'x' || raw[1] == 'X') {
				allHex := true
				for i := 2; i < len(raw); i++ {
					if !isHexDigit(raw[i]) {
						allHex = false
						break
					}
				}
				if allHex {
					s.cw.writeByte('"')
					s.cw.writeString("0x")
					for i := 2; i < len(raw); i++ {
						c := raw[i]
						if c >= 'A' && c <= 'F' {
							c += 'a' - 'A'
						}
						s.cw.writeByte(c)
					}
					s.cw.writeByte('"')
					return end, s.cw.err
				}
			}
			s.cw.writeBytes(data[pos:end])
			return end, s.cw.err
		}
		if len(raw) >= 2 && raw[0] == '0' && (raw[1] == 'x' || raw[1] == 'X') {
			s.cw.writeByte('"')
			s.cw.writeString("0x")
			if len(raw) > 2 {
				i := 2
				for i < len(raw) && raw[i] == '0' {
					i++
				}
				if i == len(raw) {
					s.cw.writeByte('0')
				} else {
					s.cw.writeBytes(raw[i:])
				}
			}
			s.cw.writeByte('"')
			return end, s.cw.err
		}
		s.cw.writeBytes(data[pos:end])
		return end, s.cw.err
	}

	decoded, err := decodeJSONString(data[pos:end])
	if err != nil {
		return 0, err
	}
	if preserveHexWidth {
		return end, writePreservedHexWidthStringTo(&s.cw, decoded)
	}
	return end, writeCanonicalStringTo(&s.cw, decoded)
}

func (s *canonicalByteScanner) emitNumber(pos int) (int, error) {
	data := s.data
	end, plainInt, err := scanNumber(data, pos)
	if err != nil {
		return 0, err
	}
	raw := data[pos:end]
	if plainInt {
		s.cw.writeBytes(raw)
		return end, s.cw.err
	}
	f, err := strconv.ParseFloat(util.B2Str(raw), 64)
	if err != nil || math.IsInf(f, 0) || math.IsNaN(f) {
		return 0, errInvalidCanonicalJSON
	}
	b, err := SonicCfg.Marshal(f)
	if err != nil {
		return 0, err
	}
	s.cw.writeBytes(b)
	return end, s.cw.err
}

func (s *canonicalByteScanner) emitArray(pos int, ign *ignoreNode, depth int) (int, error) {
	data := s.data
	pos = skipWS(data, pos+1)
	if pos >= len(data) {
		return 0, errInvalidCanonicalJSON
	}
	s.cw.writeByte('[')
	if data[pos] == ']' {
		s.cw.writeByte(']')
		return pos + 1, s.cw.err
	}
	elemIgn := ign.childForArrayElement()
	first := true
	for {
		if !first {
			s.cw.writeByte(',')
		}
		first = false
		var err error
		pos, err = s.emitValue(pos, elemIgn, depth)
		if err != nil {
			return 0, err
		}
		pos = skipWS(data, pos)
		if pos >= len(data) {
			return 0, errInvalidCanonicalJSON
		}
		if data[pos] == ',' {
			pos = skipWS(data, pos+1)
			continue
		}
		if data[pos] == ']' {
			s.cw.writeByte(']')
			return pos + 1, s.cw.err
		}
		return 0, errInvalidCanonicalJSON
	}
}

func (s *canonicalByteScanner) compareFieldKeys(a, b canonicalField) int {
	if !a.keyHasEscape && !b.keyHasEscape {
		return bytes.Compare(s.data[a.keyStart:a.keyEnd], s.data[b.keyStart:b.keyEnd])
	}
	ka := a.decodedKey
	if !a.keyHasEscape {
		ka = util.B2Str(s.data[a.keyStart:a.keyEnd])
	}
	kb := b.decodedKey
	if !b.keyHasEscape {
		kb = util.B2Str(s.data[b.keyStart:b.keyEnd])
	}
	return strings.Compare(ka, kb)
}

func (s *canonicalByteScanner) sortFieldsStable(fields []canonicalField) {
	if len(fields) <= 24 {
		// In-place stable insertion sort: zero allocations, fastest for typical JSON objects.
		for i := 1; i < len(fields); i++ {
			cur := fields[i]
			j := i - 1
			for j >= 0 && s.compareFieldKeys(fields[j], cur) > 0 {
				fields[j+1] = fields[j]
				j--
			}
			fields[j+1] = cur
		}
		return
	}
	slices.SortStableFunc(fields, s.compareFieldKeys)
}

func (s *canonicalByteScanner) emitObject(pos int, ign *ignoreNode, depth int) (int, error) {
	data := s.data
	pos = skipWS(data, pos+1)
	if pos >= len(data) {
		return 0, errInvalidCanonicalJSON
	}
	if data[pos] == '}' {
		s.cw.writeString("{}")
		return pos + 1, s.cw.err
	}

	base := len(s.fields)
	defer func() { s.fields = s.fields[:base] }()

	var endObj int
	for {
		keyQuoteStart := pos
		keyQuoteEnd, keyHasEscape, err := scanString(data, pos)
		if err != nil {
			return 0, err
		}
		keyStart := keyQuoteStart + 1
		keyEnd := keyQuoteEnd - 1
		var decodedKey string
		if keyHasEscape {
			decodedKey, err = decodeJSONString(data[keyQuoteStart:keyQuoteEnd])
			if err != nil {
				return 0, err
			}
		}

		pos = skipWS(data, keyQuoteEnd)
		if pos >= len(data) || data[pos] != ':' {
			return 0, errInvalidCanonicalJSON
		}
		valPos := skipWS(data, pos+1)

		childIgn := ign.childForObjectKey(data[keyStart:keyEnd], decodedKey, keyHasEscape)
		if childIgn != nil && childIgn.dropAll {
			endVal, err := s.skipValue(valPos, depth)
			if err != nil {
				return 0, err
			}
			pos = endVal
		} else {
			endVal, nonEmpty, err := s.scanValueForObjectField(valPos, childIgn, depth)
			if err != nil {
				return 0, err
			}
			pos = endVal
			s.fields = append(s.fields, canonicalField{
				keyStart:     keyStart,
				keyEnd:       keyEnd,
				keyHasEscape: keyHasEscape,
				decodedKey:   decodedKey,
				valStart:     valPos,
				valEnd:       endVal,
				nonEmpty:     nonEmpty,
				childIgnore:  childIgn,
			})
		}

		pos = skipWS(data, pos)
		if pos >= len(data) {
			return 0, errInvalidCanonicalJSON
		}
		if data[pos] == ',' {
			pos = skipWS(data, pos+1)
			continue
		}
		if data[pos] == '}' {
			endObj = pos + 1
			break
		}
		return 0, errInvalidCanonicalJSON
	}

	count := len(s.fields) - base
	if count == 0 {
		s.cw.writeString("{}")
		return endObj, s.cw.err
	}

	s.sortFieldsStable(s.fields[base : base+count])

	s.cw.writeByte('{')
	first := true
	for i := 0; i < count; i++ {
		// Re-index via s.fields[base+i] because emitting nested objects appends to s.fields.
		f := s.fields[base+i]
		// Last-duplicate-wins (matches Go json.Unmarshal into map[string]interface{}).
		if i+1 < count && s.compareFieldKeys(f, s.fields[base+i+1]) == 0 {
			continue
		}
		if !f.nonEmpty {
			continue
		}
		if !first {
			s.cw.writeByte(',')
		}
		first = false
		if !f.keyHasEscape {
			s.cw.writeByte('"')
			s.cw.writeBytes(data[f.keyStart:f.keyEnd])
			s.cw.writeByte('"')
		} else if err := writeJSONStringTo(&s.cw, f.decodedKey); err != nil {
			return 0, err
		}
		s.cw.writeByte(':')
		if _, err := s.emitValue(f.valStart, f.childIgnore, depth); err != nil {
			return 0, err
		}
	}
	s.cw.writeByte('}')
	if s.cw.err != nil {
		return 0, fmt.Errorf("canonical hash write failed: %w", s.cw.err)
	}
	return endObj, nil
}

package common

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/erpc/erpc/util"
)

const (
	// Match native Sonic's nesting depth limit so deeply nested payloads
	// reject identically across platforms and never overflow the stack.
	maxCanonicalJSONDepth = 4096
	maxPooledFieldCap     = 256
	maxPooledSpanMetaLen  = 256
)

var errInvalidCanonicalJSON = errors.New("invalid JSON in canonical hash")

// ignoreNode is a compiled tree of dot-separated ignoreFields paths.
// Built in O(paths) with no wildcard expansion.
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
		parts := strings.Split(p, ".")
		cur := root
		for i, part := range parts {
			if cur.dropAll {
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
	return root
}

// childForObjectKey mirrors removeFieldsRecursive's precedence: an explicit
// key entry takes precedence over a sibling wildcard entry.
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

type fieldSpan struct {
	keyStart     int // first byte inside quotes
	keyEnd       int // closing quote index
	keyHasEscape bool
	decodedKey   string
	valStart     int
	nonEmpty     bool
	childIgnore  *ignoreNode
}

type containerSpan struct {
	end      int
	nonEmpty bool
}

type canonicalByteScanner struct {
	data     []byte
	cw       canonicalHasher
	fields   []fieldSpan
	spanMeta map[int]containerSpan
}

var canonicalScannerPool = sync.Pool{
	New: func() any {
		return &canonicalByteScanner{
			fields: make([]fieldSpan, 0, 64),
		}
	},
}

func borrowCanonicalScanner(data []byte, w io.Writer) *canonicalByteScanner {
	s := canonicalScannerPool.Get().(*canonicalByteScanner)
	s.data = data
	s.cw.w = w
	s.cw.n = 0
	s.cw.err = nil
	s.fields = s.fields[:0]
	if len(s.spanMeta) > 0 {
		clear(s.spanMeta)
	}
	return s
}

func returnCanonicalScanner(s *canonicalByteScanner) {
	if s == nil {
		return
	}
	s.data = nil
	s.cw.w = nil
	s.cw.n = 0
	s.cw.err = nil
	if cap(s.fields) > maxPooledFieldCap {
		s.fields = make([]fieldSpan, 0, 64)
	} else {
		clear(s.fields[:cap(s.fields)])
		s.fields = s.fields[:0]
	}
	if len(s.spanMeta) > maxPooledSpanMetaLen {
		s.spanMeta = nil
	} else if len(s.spanMeta) > 0 {
		clear(s.spanMeta)
	}
	canonicalScannerPool.Put(s)
}

// canonicalHashJSONBytes computes the canonical SHA-256 hex digest directly
// from raw JSON bytes without unmarshaling into intermediate Go maps or slices.
func canonicalHashJSONBytes(raw []byte, normalizeRootQuantity bool, ignoreFields []string) (string, error) {
	h := sha256.New()
	if err := canonicalizeJSONBytesTo(h, raw, normalizeRootQuantity, ignoreFields); err != nil {
		return "", err
	}
	var sum [sha256.Size]byte
	return hex.EncodeToString(h.Sum(sum[:0])), nil
}

// canonicalizeJSONBytesTo streams canonical JSON bytes for raw into w in strict
// O(N) time by memoizing nested container spans during scanning.
func canonicalizeJSONBytesTo(w io.Writer, raw []byte, normalizeRootQuantity bool, ignoreFields []string) error {
	ign := compileIgnoreTree(ignoreFields)
	s := borrowCanonicalScanner(raw, w)
	defer returnCanonicalScanner(s)

	pos := skipWS(raw, 0)
	if pos >= len(raw) {
		return errInvalidCanonicalJSON
	}

	var err error
	if !normalizeRootQuantity && raw[pos] == '"' {
		pos, err = s.emitString(pos, true)
	} else {
		pos, err = s.emitValue(pos, ign, 0)
	}
	if err != nil {
		return err
	}
	if skipWS(raw, pos) != len(raw) {
		return errInvalidCanonicalJSON
	}
	return s.cw.flush()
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

func matchLiteral(data []byte, pos int, lit string) bool {
	return pos+len(lit) <= len(data) && util.B2Str(data[pos:pos+len(lit)]) == lit
}

// scanString scans a JSON string starting at data[pos] == '"'.
// Backslashes, control bytes (< 0x20), and non-ASCII bytes (>= 0x80) set
// hasEscape=true so SonicCfg.Unmarshal decides tolerance and decoding identically.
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
		if c < 0x20 || c >= 0x80 {
			hasEscape = true
		}
		pos++
	}
	return 0, false, errInvalidCanonicalJSON
}

func isHexDigit(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

// scanNumber validates an RFC 8259 JSON number and reports whether it is a
// canonical integer (no '.', 'e'/'E', not '-0', at most 15 digits so float64 is exact).
func scanNumber(data []byte, pos int) (end int, plainInt bool, err error) {
	n := len(data)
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
	isPlain := !hasFracOrExp && intDigits <= 15 && !(neg && intDigits == 1 && data[intStart] == '0')
	return pos, isPlain, nil
}

func parseJSONFloat(raw []byte) (float64, error) {
	f, err := strconv.ParseFloat(util.B2Str(raw), 64)
	if err != nil || math.IsInf(f, 0) || math.IsNaN(f) {
		return 0, errInvalidCanonicalJSON
	}
	return f, nil
}

func decodeJSONString(rawQuoted []byte) (string, error) {
	var s string
	if err := SonicCfg.Unmarshal(rawQuoted, &s); err != nil {
		return "", err
	}
	return s, nil
}

func (s *canonicalByteScanner) recordSpan(pos int, sp containerSpan) {
	if s.spanMeta == nil {
		s.spanMeta = make(map[int]containerSpan, 16)
	}
	s.spanMeta[pos] = sp
}

type scanMode uint8

const (
	scanModeIgnore    scanMode = iota // inside a dropAll ignored subtree: validate only, never memoize
	scanModeArrayElem                 // element inside an array: validate only, never memoize array spans
	scanModeObjField                  // object field inside an array scan: memoize deep (>=8) array spans for O(N) alternating nesting
	scanModeCheck                     // active object field: check emptyishness and memoize container spans
)

// scanValue advances past one JSON value and reports whether it survives
// emptyish object-field omission under ign (when mode == scanModeCheck).
// Container spans are memoized in s.spanMeta so nested values are scanned once (strict O(N)).
func (s *canonicalByteScanner) scanValue(pos int, ign *ignoreNode, depth int, mode scanMode) (end int, nonEmpty bool, err error) {
	checkNonEmpty := mode == scanModeCheck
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
			if !checkNonEmpty {
				return end, false, nil
			}
			return end, !isEmptyishString(util.B2Str(data[pos+1 : end-1])), nil
		}
		decoded, err := decodeJSONString(data[pos:end])
		if err != nil {
			return 0, false, err
		}
		if !checkNonEmpty {
			return end, false, nil
		}
		return end, !isEmptyishString(decoded), nil

	case 'n':
		if matchLiteral(data, pos, "null") {
			return pos + 4, false, nil
		}
		return 0, false, errInvalidCanonicalJSON

	case 't':
		if matchLiteral(data, pos, "true") {
			return pos + 4, true, nil
		}
		return 0, false, errInvalidCanonicalJSON

	case 'f':
		if matchLiteral(data, pos, "false") {
			return pos + 5, true, nil
		}
		return 0, false, errInvalidCanonicalJSON

	case '[':
		if depth >= maxCanonicalJSONDepth {
			return 0, false, errInvalidCanonicalJSON
		}
		if sp, ok := s.spanMeta[pos]; ok {
			return sp.end, sp.nonEmpty, nil
		}
		p := skipWS(data, pos+1)
		if p >= len(data) {
			return 0, false, errInvalidCanonicalJSON
		}
		if data[p] == ']' {
			return p + 1, false, nil
		}
		elemMode := scanModeArrayElem
		if mode == scanModeIgnore {
			elemMode = scanModeIgnore
		}
		for {
			p, _, err = s.scanValue(p, nil, depth+1, elemMode)
			if err != nil {
				return 0, false, err
			}
			p = skipWS(data, p)
			if p >= len(data) {
				return 0, false, errInvalidCanonicalJSON
			}
			if data[p] == ',' {
				p = skipWS(data, p+1)
				continue
			}
			if data[p] == ']' {
				endArr := p + 1
				// Only array-valued object fields are ever re-queried by emitObject.
				// Memoizing deep (>=8) object-field arrays guarantees O(N) on alternating
				// array/object nesting without inflating spanMeta on deep pure arrays or
				// shallow root-object arrays.
				if checkNonEmpty || (mode == scanModeObjField && depth >= 8) {
					s.recordSpan(pos, containerSpan{end: endArr, nonEmpty: true})
				}
				return endArr, true, nil
			}
			return 0, false, errInvalidCanonicalJSON
		}

	case '{':
		if depth >= maxCanonicalJSONDepth {
			return 0, false, errInvalidCanonicalJSON
		}
		if checkNonEmpty {
			if sp, ok := s.spanMeta[pos]; ok {
				return sp.end, sp.nonEmpty, nil
			}
		}
		base := len(s.fields)
		endObj, anyNonEmpty, anyEmptyAfterNonEmpty, err := s.scanObjectEntries(pos, ign, depth+1, checkNonEmpty, mode == scanModeIgnore)
		if err != nil {
			s.fields = s.fields[:base]
			return 0, false, err
		}
		if !checkNonEmpty {
			s.fields = s.fields[:base]
			return endObj, false, nil
		}
		survives := anyNonEmpty
		if anyNonEmpty && anyEmptyAfterNonEmpty {
			survives = s.objectHasSurvivingNonEmpty(s.fields[base:])
		}
		s.fields = s.fields[:base]
		s.recordSpan(pos, containerSpan{end: endObj, nonEmpty: survives})
		return endObj, survives, nil

	default:
		end, plainInt, err := scanNumber(data, pos)
		if err != nil {
			return 0, false, err
		}
		if plainInt {
			return end, !(end-pos == 1 && data[pos] == '0'), nil
		}
		f, err := parseJSONFloat(data[pos:end])
		if err != nil {
			return 0, false, err
		}
		return end, f != 0, nil
	}
}

// scanObjectEntries parses every key:value entry of the object at data[pos] == '{'.
// When recordFields is true, surviving (non-ignored) entries are appended to s.fields.
func (s *canonicalByteScanner) scanObjectEntries(
	pos int,
	ign *ignoreNode,
	depth int,
	recordFields bool,
	ignored bool,
) (endObj int, anyNonEmpty bool, anyEmptyAfterNonEmpty bool, err error) {
	data := s.data
	pos = skipWS(data, pos+1)
	if pos >= len(data) {
		return 0, false, false, errInvalidCanonicalJSON
	}
	if data[pos] == '}' {
		return pos + 1, false, false, nil
	}
	for {
		keyQuoteStart := pos
		keyQuoteEnd, keyHasEscape, err := scanString(data, pos)
		if err != nil {
			return 0, false, false, err
		}
		keyStart := keyQuoteStart + 1
		keyEnd := keyQuoteEnd - 1
		var decodedKey string
		if keyHasEscape {
			decodedKey, err = decodeJSONString(data[keyQuoteStart:keyQuoteEnd])
			if err != nil {
				return 0, false, false, err
			}
		}

		pos = skipWS(data, keyQuoteEnd)
		if pos >= len(data) || data[pos] != ':' {
			return 0, false, false, errInvalidCanonicalJSON
		}
		valPos := skipWS(data, pos+1)

		var childIgn *ignoreNode
		if recordFields {
			childIgn = ign.childForObjectKey(data[keyStart:keyEnd], decodedKey, keyHasEscape)
		}
		if ignored || (childIgn != nil && childIgn.dropAll) {
			endVal, _, err := s.scanValue(valPos, nil, depth, scanModeIgnore)
			if err != nil {
				return 0, false, false, err
			}
			pos = endVal
		} else if !recordFields {
			endVal, _, err := s.scanValue(valPos, nil, depth, scanModeObjField)
			if err != nil {
				return 0, false, false, err
			}
			pos = endVal
		} else {
			endVal, nonEmpty, err := s.scanValue(valPos, childIgn, depth, scanModeCheck)
			if err != nil {
				return 0, false, false, err
			}
			pos = endVal
			if nonEmpty {
				anyNonEmpty = true
			} else if anyNonEmpty {
				anyEmptyAfterNonEmpty = true
			}
			s.fields = append(s.fields, fieldSpan{
				keyStart:     keyStart,
				keyEnd:       keyEnd,
				keyHasEscape: keyHasEscape,
				decodedKey:   decodedKey,
				valStart:     valPos,
				nonEmpty:     nonEmpty,
				childIgnore:  childIgn,
			})
		}

		pos = skipWS(data, pos)
		if pos >= len(data) {
			return 0, false, false, errInvalidCanonicalJSON
		}
		if data[pos] == ',' {
			pos = skipWS(data, pos+1)
			continue
		}
		if data[pos] == '}' {
			return pos + 1, anyNonEmpty, anyEmptyAfterNonEmpty, nil
		}
		return 0, false, false, errInvalidCanonicalJSON
	}
}

func (s *canonicalByteScanner) fieldKeyStr(f fieldSpan) string {
	if f.keyHasEscape {
		return f.decodedKey
	}
	return util.B2Str(s.data[f.keyStart:f.keyEnd])
}

func (s *canonicalByteScanner) compareFieldKeys(a, b fieldSpan) int {
	if !a.keyHasEscape && !b.keyHasEscape {
		return bytes.Compare(s.data[a.keyStart:a.keyEnd], s.data[b.keyStart:b.keyEnd])
	}
	return strings.Compare(s.fieldKeyStr(a), s.fieldKeyStr(b))
}

func (s *canonicalByteScanner) objectHasSurvivingNonEmpty(fields []fieldSpan) bool {
	if len(fields) > 32 {
		lastNonEmpty := make(map[string]bool, len(fields))
		for i := range fields {
			lastNonEmpty[s.fieldKeyStr(fields[i])] = fields[i].nonEmpty
		}
		for _, v := range lastNonEmpty {
			if v {
				return true
			}
		}
		return false
	}
	for i := 0; i < len(fields); i++ {
		if !fields[i].nonEmpty {
			continue
		}
		overwritten := false
		for j := i + 1; j < len(fields); j++ {
			if s.compareFieldKeys(fields[i], fields[j]) == 0 {
				overwritten = true
				break
			}
		}
		if !overwritten {
			return true
		}
	}
	return false
}

func (s *canonicalByteScanner) emitValue(pos int, ign *ignoreNode, depth int) (int, error) {
	data := s.data
	pos = skipWS(data, pos)
	if pos >= len(data) {
		return 0, errInvalidCanonicalJSON
	}
	switch data[pos] {
	case '{':
		return s.emitObject(pos, ign, depth)
	case '[':
		return s.emitArray(pos, ign, depth)
	case '"':
		return s.emitString(pos, false)
	case 't':
		if matchLiteral(data, pos, "true") {
			s.cw.writeString("true")
			return pos + 4, s.cw.err
		}
		return 0, errInvalidCanonicalJSON
	case 'f':
		if matchLiteral(data, pos, "false") {
			s.cw.writeString("false")
			return pos + 5, s.cw.err
		}
		return 0, errInvalidCanonicalJSON
	case 'n':
		if matchLiteral(data, pos, "null") {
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
	var str string
	if !hasEscape {
		str = util.B2Str(data[pos+1 : end-1])
	} else {
		str, err = decodeJSONString(data[pos:end])
		if err != nil {
			return 0, err
		}
	}
	if preserveHexWidth {
		return end, writePreservedHexWidthStringTo(&s.cw, str)
	}
	return end, writeCanonicalStringTo(&s.cw, str)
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
	f, err := parseJSONFloat(raw)
	if err != nil {
		return 0, err
	}
	if f == 0 {
		// Normalize -0, -0.0, 0.0, and 0e0 identically to "0" across Sonic and stdlib backends.
		s.cw.writeByte('0')
		return end, s.cw.err
	}
	b, err := SonicCfg.Marshal(f)
	if err != nil {
		return 0, err
	}
	s.cw.writeBytes(b)
	return end, s.cw.err
}

func (s *canonicalByteScanner) emitArray(pos int, ign *ignoreNode, depth int) (int, error) {
	if depth >= maxCanonicalJSONDepth {
		return 0, errInvalidCanonicalJSON
	}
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
		pos, err = s.emitValue(pos, elemIgn, depth+1)
		if err != nil {
			return 0, err
		}
		// Bound spanMeta memory across large top-level arrays (e.g. block transactions)
		// because byte offsets strictly advance and earlier elements are never revisited.
		// Drop the map rather than clearing when it exceeded maxPooledSpanMetaLen so
		// oversized bucket tables are not retained in canonicalScannerPool.
		if depth <= 1 && len(s.spanMeta) > 64 {
			if len(s.spanMeta) > maxPooledSpanMetaLen {
				s.spanMeta = nil
			} else {
				clear(s.spanMeta)
			}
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

func (s *canonicalByteScanner) emitObject(pos int, ign *ignoreNode, depth int) (int, error) {
	if depth >= maxCanonicalJSONDepth {
		return 0, errInvalidCanonicalJSON
	}
	base := len(s.fields)
	endObj, _, _, err := s.scanObjectEntries(pos, ign, depth+1, true, false)
	if err != nil {
		s.fields = s.fields[:base]
		return 0, err
	}

	count := len(s.fields) - base
	if count == 0 {
		s.fields = s.fields[:base]
		s.cw.writeString("{}")
		return endObj, s.cw.err
	}

	slices.SortStableFunc(s.fields[base:base+count], s.compareFieldKeys)

	s.cw.writeByte('{')
	first := true
	for i := 0; i < count; i++ {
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
			s.cw.writeBytes(s.data[f.keyStart:f.keyEnd])
			s.cw.writeByte('"')
		} else if err := writeJSONStringTo(&s.cw, f.decodedKey); err != nil {
			s.fields = s.fields[:base]
			return 0, err
		}
		s.cw.writeByte(':')
		if _, err := s.emitValue(f.valStart, f.childIgnore, depth+1); err != nil {
			s.fields = s.fields[:base]
			return 0, err
		}
	}
	s.fields = s.fields[:base]
	s.cw.writeByte('}')
	return endObj, s.cw.err
}

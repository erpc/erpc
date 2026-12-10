package common

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
)

const maxJsonNestingDepth = 10000

// jsonStrStop marks ASCII bytes that end the fast inner string scan:
// control characters (< 0x20), '"', and '\\'.
var jsonStrStop = [256]byte{
	1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1,
	1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1,
	'"':  1,
	'\\': 1,
}

// scanJsonRpcObject validates data as a single RFC 8259 JSON object in one pass
// and returns raw slices of data for its top-level "id", "result", and "error"
// members. Duplicate keys resolve last-wins, matching encoding/json.
// When data is not one valid JSON object, badPos is the index of the first
// offending byte (>= 0); otherwise badPos is -1.
func scanJsonRpcObject(data []byte) (idRaw, resultRaw, errorRaw []byte, badPos int) {
	n := len(data)
	i := skipJSONSpace(data, 0)
	if i >= n || data[i] != '{' {
		return nil, nil, nil, i
	}
	i = skipJSONSpace(data, i+1)
	if i >= n {
		return nil, nil, nil, n
	}
	if data[i] == '}' {
		i = skipJSONSpace(data, i+1)
		if i != n {
			return nil, nil, nil, i
		}
		return nil, nil, nil, -1
	}

	for {
		if i >= n || data[i] != '"' {
			return nil, nil, nil, i
		}
		keyStart := i
		next, hasEsc, bad := scanJSONString(data, i)
		if bad >= 0 {
			return nil, nil, nil, bad
		}
		i = skipJSONSpace(data, next)
		if i >= n || data[i] != ':' {
			return nil, nil, nil, i
		}
		valStart := skipJSONSpace(data, i+1)
		valEnd, bad := scanJSONValue(data, valStart)
		if bad >= 0 {
			return nil, nil, nil, bad
		}

		if !hasEsc {
			key := data[keyStart+1 : next-1]
			switch len(key) {
			case 2:
				if key[0] == 'i' && key[1] == 'd' {
					idRaw = data[valStart:valEnd]
				}
			case 5:
				if string(key) == "error" {
					errorRaw = data[valStart:valEnd]
				}
			case 6:
				if string(key) == "result" {
					resultRaw = data[valStart:valEnd]
				}
			}
		} else {
			var key string
			if json.Unmarshal(data[keyStart:next], &key) == nil {
				switch key {
				case "id":
					idRaw = data[valStart:valEnd]
				case "result":
					resultRaw = data[valStart:valEnd]
				case "error":
					errorRaw = data[valStart:valEnd]
				}
			}
		}

		i = skipJSONSpace(data, valEnd)
		if i >= n {
			return nil, nil, nil, n
		}
		if data[i] == ',' {
			i = skipJSONSpace(data, i+1)
			continue
		}
		if data[i] == '}' {
			i = skipJSONSpace(data, i+1)
			if i != n {
				return nil, nil, nil, i
			}
			return idRaw, resultRaw, errorRaw, -1
		}
		return nil, nil, nil, i
	}
}

func skipJSONSpace(data []byte, i int) int {
	for i < len(data) {
		switch data[i] {
		case ' ', '\t', '\r', '\n':
			i++
		default:
			return i
		}
	}
	return i
}

// scanJSONString validates a JSON string starting at data[i] == '"', returning
// the index after the closing '"', whether any escape sequence appeared, and
// badPos (-1 when valid).
func scanJSONString(data []byte, i int) (next int, hasEsc bool, badPos int) {
	const (
		lo = 0x0101010101010101
		hi = 0x8080808080808080
	)
	i++
	n := len(data)
	for i < n {
		// SWAR fast path: advance 8 plain ASCII bytes at a time when every lane
		// is in [0x20, 0x7f] and none is '"' (0x22) or '\\' (0x5c).
		for i+8 <= n {
			w := binary.LittleEndian.Uint64(data[i:])
			q := w ^ (uint64('"') * lo)
			bs := w ^ (uint64('\\') * lo)
			if (w|(w-0x20*lo)|(q-lo)|(bs-lo))&hi != 0 {
				break
			}
			i += 8
		}
		for i < n {
			c := data[i]
			if jsonStrStop[c] == 0 {
				i++
				continue
			}
			if c == '"' {
				return i + 1, hasEsc, -1
			}
			if c == '\\' {
				hasEsc = true
				i++
				if i >= n {
					return i, hasEsc, i - 1
				}
				switch data[i] {
				case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
					i++
				case 'u':
					if i+5 > n {
						return i, hasEsc, i
					}
					for k := 1; k <= 4; k++ {
						h := data[i+k]
						if !('0' <= h && h <= '9' || 'a' <= h && h <= 'f' || 'A' <= h && h <= 'F') {
							return i, hasEsc, i
						}
					}
					i += 5
				default:
					return i, hasEsc, i
				}
				break // resume SWAR fast path after escape
			}
			// Unescaped control character (< 0x20).
			return i, hasEsc, i
		}
	}
	return n, hasEsc, n
}

func scanJSONNumber(data []byte, i int) (int, int) {
	n := len(data)
	if i < n && data[i] == '-' {
		i++
	}
	if i >= n {
		return i, i
	}
	if data[i] == '0' {
		i++
	} else if '1' <= data[i] && data[i] <= '9' {
		i++
		for i < n && '0' <= data[i] && data[i] <= '9' {
			i++
		}
	} else {
		return i, i
	}
	if i < n && data[i] == '.' {
		i++
		if i >= n || data[i] < '0' || data[i] > '9' {
			return i, i
		}
		for i < n && '0' <= data[i] && data[i] <= '9' {
			i++
		}
	}
	if i < n && (data[i] == 'e' || data[i] == 'E') {
		i++
		if i < n && (data[i] == '+' || data[i] == '-') {
			i++
		}
		if i >= n || data[i] < '0' || data[i] > '9' {
			return i, i
		}
		for i < n && '0' <= data[i] && data[i] <= '9' {
			i++
		}
	}
	return i, -1
}

// scanJSONValue validates one JSON value starting at data[i] using an explicit
// stack (stack-allocated for typical depths) so deeply nested inputs cannot
// overflow the Go call stack.
func scanJSONValue(data []byte, i int) (int, int) {
	const maxNestedDepth = maxJsonNestingDepth - 1 // top-level '{' is depth 1
	var stackBuf [64]byte
	stack := stackBuf[:0]
	n := len(data)

	for {
		if i >= n {
			return n, n
		}
		switch data[i] {
		case '"':
			next, _, bad := scanJSONString(data, i)
			if bad >= 0 {
				return next, bad
			}
			i = next
		case '{':
			if len(stack) >= maxNestedDepth {
				return i, i
			}
			i = skipJSONSpace(data, i+1)
			if i >= n {
				return n, n
			}
			if data[i] == '}' {
				i++
			} else {
				stack = append(stack, '{')
				if data[i] != '"' {
					return i, i
				}
				next, _, bad := scanJSONString(data, i)
				if bad >= 0 {
					return next, bad
				}
				i = skipJSONSpace(data, next)
				if i >= n || data[i] != ':' {
					return i, i
				}
				i = skipJSONSpace(data, i+1)
				continue
			}
		case '[':
			if len(stack) >= maxNestedDepth {
				return i, i
			}
			i = skipJSONSpace(data, i+1)
			if i >= n {
				return n, n
			}
			if data[i] == ']' {
				i++
			} else {
				stack = append(stack, '[')
				continue
			}
		case 't':
			if i+4 <= n && data[i+1] == 'r' && data[i+2] == 'u' && data[i+3] == 'e' {
				i += 4
			} else {
				return i, i
			}
		case 'f':
			if i+5 <= n && data[i+1] == 'a' && data[i+2] == 'l' && data[i+3] == 's' && data[i+4] == 'e' {
				i += 5
			} else {
				return i, i
			}
		case 'n':
			if i+4 <= n && data[i+1] == 'u' && data[i+2] == 'l' && data[i+3] == 'l' {
				i += 4
			} else {
				return i, i
			}
		default:
			next, bad := scanJSONNumber(data, i)
			if bad >= 0 {
				return next, bad
			}
			i = next
		}

		for len(stack) > 0 {
			i = skipJSONSpace(data, i)
			if i >= n {
				return n, n
			}
			top := stack[len(stack)-1]
			if top == '[' {
				if data[i] == ',' {
					i = skipJSONSpace(data, i+1)
					goto nextValue
				}
				if data[i] == ']' {
					i++
					stack = stack[:len(stack)-1]
					continue
				}
				return i, i
			}
			// top == '{'
			if data[i] == ',' {
				i = skipJSONSpace(data, i+1)
				if i >= n || data[i] != '"' {
					return i, i
				}
				next, _, bad := scanJSONString(data, i)
				if bad >= 0 {
					return next, bad
				}
				i = skipJSONSpace(data, next)
				if i >= n || data[i] != ':' {
					return i, i
				}
				i = skipJSONSpace(data, i+1)
				goto nextValue
			}
			if data[i] == '}' {
				i++
				stack = stack[:len(stack)-1]
				continue
			}
			return i, i
		}
		return i, -1
	nextValue:
	}
}

// jsonSyntaxError quotes the body around pos: a text/HTML error page from an
// upstream is only diagnosable from its words.
func jsonSyntaxError(data []byte, pos int) error {
	pos = min(max(pos, 0), len(data))
	return fmt.Errorf("invalid JSON object at index %d near %q", pos, data[max(pos-32, 0):min(pos+32, len(data))])
}

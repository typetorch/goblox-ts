package luau

import "regexp"

// Ports of LuauAST/util/*.ts.

var luauMetamethods = map[string]bool{
	"__index": true, "__newindex": true, "__call": true, "__concat": true, "__unm": true, "__add": true,
	"__sub": true, "__mul": true, "__div": true, "__mod": true, "__pow": true, "__tostring": true,
	"__metatable": true, "__eq": true, "__lt": true, "__le": true, "__mode": true, "__gc": true,
	"__len": true,
}

// IsMetamethod returns true if the given string is a valid Luau metamethod.
func IsMetamethod(id string) bool { return luauMetamethods[id] }

var luauReservedClassFields = map[string]bool{"__index": true, "new": true}

// IsReservedClassField is LuauAST/util/isReservedClassField.ts.
func IsReservedClassField(id string) bool { return luauReservedClassFields[id] }

// IsReservedIdentifier is LuauAST/util/isReservedIdentifier.ts.
func IsReservedIdentifier(id string) bool { return globalsKeys[id] }

// LuauReservedKeywords is LUAU_RESERVED_KEYWORDS.
var LuauReservedKeywords = map[string]bool{
	"and": true, "break": true, "do": true, "else": true, "elseif": true, "end": true, "false": true,
	"for": true, "function": true, "if": true, "in": true, "local": true, "nil": true, "not": true,
	"or": true, "repeat": true, "return": true, "then": true, "true": true, "until": true, "while": true,
}

// LuauIdentifierRegex is LUAU_IDENTIFIER_REGEX.
var LuauIdentifierRegex = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func isIdentifierText(id string) bool {
	if len(id) == 0 {
		return false
	}
	for i := range len(id) {
		c := id[i]
		if c == '_' || (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (i > 0 && c >= '0' && c <= '9') {
			continue
		}
		return false
	}
	return true
}

// IsValidIdentifier returns true if the given string is a valid Luau identifier, and does not conflict
// with a temporary identifier.
func IsValidIdentifier(id string) bool {
	if !isIdentifierText(id) {
		return false
	}
	// Longest Luau keyword is "function" (8 bytes), shortest is "do"/"if"/"in"/"or" (2 bytes).
	if len(id) >= 2 && len(id) <= 8 && id[0] >= 'a' && id[0] <= 'w' {
		return !LuauReservedKeywords[id]
	}
	return true
}

func isASCIIHex(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

// IsValidNumberLiteral is LuauAST/util/isValidNumberLiteral.ts.
// Matches decimal (`(?:\d[\d_]*(?:\.[\d_]*)?|\.\d[\d_]*)(?:[eE][+-]?_*\d[\d_]*)?`),
// binary (`0_*[bB]_*[01][01_]*`), or hexadecimal (`0_*[xX]_*[\da-fA-F][\da-fA-F_]*`).
func IsValidNumberLiteral(text string) bool {
	n := len(text)
	if n == 0 {
		return false
	}
	if text[0] == '0' {
		i := 1
		for i < n && text[i] == '_' {
			i++
		}
		if i < n && (text[i] == 'b' || text[i] == 'B') {
			i++
			for i < n && text[i] == '_' {
				i++
			}
			if i >= n || (text[i] != '0' && text[i] != '1') {
				return false
			}
			for i++; i < n; i++ {
				if text[i] != '0' && text[i] != '1' && text[i] != '_' {
					return false
				}
			}
			return true
		}
		if i < n && (text[i] == 'x' || text[i] == 'X') {
			i++
			for i < n && text[i] == '_' {
				i++
			}
			if i >= n || !isASCIIHex(text[i]) {
				return false
			}
			for i++; i < n; i++ {
				if !isASCIIHex(text[i]) && text[i] != '_' {
					return false
				}
			}
			return true
		}
	}

	i := 0
	if text[0] >= '0' && text[0] <= '9' {
		i++
		for i < n && ((text[i] >= '0' && text[i] <= '9') || text[i] == '_') {
			i++
		}
		if i < n && text[i] == '.' {
			i++
			for i < n && ((text[i] >= '0' && text[i] <= '9') || text[i] == '_') {
				i++
			}
		}
	} else if text[0] == '.' {
		i++
		if i >= n || text[i] < '0' || text[i] > '9' {
			return false
		}
		i++
		for i < n && ((text[i] >= '0' && text[i] <= '9') || text[i] == '_') {
			i++
		}
	} else {
		return false
	}

	if i < n && (text[i] == 'e' || text[i] == 'E') {
		i++
		if i < n && (text[i] == '+' || text[i] == '-') {
			i++
		}
		for i < n && text[i] == '_' {
			i++
		}
		if i >= n || text[i] < '0' || text[i] > '9' {
			return false
		}
		i++
		for i < n && ((text[i] >= '0' && text[i] <= '9') || text[i] == '_') {
			i++
		}
	}
	return i == n
}

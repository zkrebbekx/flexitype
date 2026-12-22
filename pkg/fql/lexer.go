package fql

import (
	"strings"
	"unicode"
)

// lex tokenises the input. Strings take double or single quotes with
// backslash escapes; identifiers are [a-zA-Z_][a-zA-Z0-9_]*.
func lex(input string) ([]Token, error) {
	var tokens []Token
	i := 0
	for i < len(input) {
		if unicode.IsSpace(rune(input[i])) {
			i++
			continue
		}
		tok, next, err := lexToken(input, i)
		if err != nil {
			return nil, err
		}
		tokens = append(tokens, tok)
		i = next
	}
	tokens = append(tokens, Token{TokenEOF, "", len(input)})
	return tokens, nil
}

// lexToken reads the token that starts at input[i], and returns it with the
// offset just past it.
func lexToken(input string, i int) (Token, int, error) {
	c := rune(input[i])
	if kind, ok := singleCharKind(c); ok {
		return Token{kind, string(c), i}, i + 1, nil
	}
	switch {
	case c == '!':
		if i+1 >= len(input) || input[i+1] != '=' {
			return Token{}, 0, errorf(i, "unexpected '!' (did you mean '!=')")
		}
		return Token{TokenOp, "!=", i}, i + 2, nil
	case c == '>' || c == '<':
		op := string(c)
		if i+1 < len(input) && input[i+1] == '=' {
			op += "="
		}
		return Token{TokenOp, op, i}, i + len(op), nil
	case c == '"' || c == '\'':
		return lexString(input, i)
	case unicode.IsDigit(c) || (c == '-' && i+1 < len(input) && unicode.IsDigit(rune(input[i+1]))):
		return lexNumber(input, i)
	case unicode.IsLetter(c) || c == '_':
		start := i
		for i < len(input) && (unicode.IsLetter(rune(input[i])) || unicode.IsDigit(rune(input[i])) || input[i] == '_') {
			i++
		}
		return Token{TokenIdent, input[start:i], start}, i, nil
	default:
		return Token{}, 0, errorf(i, "unexpected character %q", string(c))
	}
}

// singleCharKind returns the kind of a token that is one character long.
func singleCharKind(c rune) (TokenKind, bool) {
	switch c {
	case '(':
		return TokenLParen, true
	case ')':
		return TokenRParen, true
	case '{':
		return TokenLBrace, true
	case '}':
		return TokenRBrace, true
	case ',':
		return TokenComma, true
	case '.':
		return TokenDot, true
	case '=':
		return TokenOp, true
	default:
		return 0, false
	}
}

// lexString reads a quoted string that starts at input[start].
func lexString(input string, start int) (Token, int, error) {
	quote := input[start]
	i := start + 1
	var sb strings.Builder
	for i < len(input) {
		if input[i] == '\\' && i+1 < len(input) {
			sb.WriteByte(input[i+1])
			i += 2
			continue
		}
		if input[i] == quote {
			return Token{TokenString, sb.String(), start}, i + 1, nil
		}
		sb.WriteByte(input[i])
		i++
	}
	return Token{}, 0, errorf(start, "unterminated string")
}

// lexNumber reads a number, with an optional sign and fraction, that starts
// at input[start].
func lexNumber(input string, start int) (Token, int, error) {
	i := skipDigits(input, start+1)
	// An optional single fractional part: exactly one dot, then at least
	// one digit. Rejects a trailing dot (1.) and empty fraction (1..2) at
	// the offending position.
	if i < len(input) && input[i] == '.' {
		i++
		if i >= len(input) || !unicode.IsDigit(rune(input[i])) {
			return Token{}, 0, errorf(i, "malformed number: a decimal point must be followed by a digit")
		}
		i = skipDigits(input, i)
	}
	// A further dot means a malformed literal like 1.2.3 — flag it rather
	// than silently splitting into two tokens.
	if i < len(input) && input[i] == '.' {
		return Token{}, 0, errorf(i, "malformed number: only one decimal point is allowed")
	}
	return Token{TokenNumber, input[start:i], start}, i, nil
}

// skipDigits returns the offset of the first non-digit at or after i.
func skipDigits(input string, i int) int {
	for i < len(input) && unicode.IsDigit(rune(input[i])) {
		i++
	}
	return i
}

// Package expressions fills manifests from an object with CEL expressions, written as ${...}.
package expressions

import (
	"fmt"
	"strings"
)

const (
	expressionStart = "${"
	escapedStart    = "$${"
)

// part is a piece of text: either a literal or a CEL expression.
type part struct {
	literal    string
	expression string
}

func parse(text string) ([]part, error) {
	var parts []part
	var literal strings.Builder
	endLiteral := func() {
		if literal.Len() > 0 {
			parts = append(parts, part{literal: literal.String()})
			literal.Reset()
		}
	}

	for position := 0; position < len(text); {
		rest := text[position:]
		switch {
		case strings.HasPrefix(rest, escapedStart):
			literal.WriteString(expressionStart)
			position += len(escapedStart)
		case strings.HasPrefix(rest, expressionStart):
			length := expressionLength(rest[len(expressionStart):])
			if length < 0 {
				return nil, fmt.Errorf(`"%s" has no closing }; write $${ for a literal ${`, firstLine(rest))
			}
			end := len(expressionStart) + length
			expression := strings.TrimSpace(rest[len(expressionStart):end])
			if expression == "" {
				return nil, fmt.Errorf(`"%s" has an empty expression; write $${ for a literal ${`, rest[:end+1])
			}
			endLiteral()
			parts = append(parts, part{expression: expression})
			position += end + 1
		default:
			literal.WriteByte(text[position])
			position++
		}
	}
	endLiteral()
	return parts, nil
}

// expressionLength finds the } that closes an expression, skipping those in CEL maps and strings.
// It is -1 when there is none.
func expressionLength(text string) int {
	openBraces := 0
	for i := 0; i < len(text); i++ {
		switch text[i] {
		case '{':
			openBraces++
		case '}':
			if openBraces == 0 {
				return i
			}
			openBraces--
		case '"', '\'':
			length := celStringLength(text[i:], isRawString(text[max(0, i-2):i]))
			if length < 0 {
				return -1
			}
			i += length - 1
		}
	}
	return -1
}

// celStringLength is the length of the CEL string text starts with, quotes included, or -1 when it isn't closed.
func celStringLength(text string, raw bool) int {
	quote := text[:1]
	if triple := strings.Repeat(quote, 3); strings.HasPrefix(text, triple) {
		quote = triple
	}
	for i := len(quote); i < len(text); i++ {
		if text[i] == '\\' && !raw {
			i++
			continue
		}
		if strings.HasPrefix(text[i:], quote) {
			return i + len(quote)
		}
	}
	return -1
}

// CEL marks a raw string with r, on its own or next to the b that marks bytes.
func isRawString(textBeforeQuote string) bool {
	prefix := strings.ToLower(textBeforeQuote)
	return strings.HasSuffix(prefix, "r") || strings.HasSuffix(prefix, "rb")
}

func firstLine(text string) string {
	line, _, _ := strings.Cut(text, "\n")
	return line
}

// EscapeLiterals returns a copy of a JSON value in which no text is read as an expression.
func EscapeLiterals(value any) any {
	return replaceText(value, strings.NewReplacer(expressionStart, escapedStart))
}

// UnescapeLiterals undoes EscapeLiterals. It leaves expressions as they are.
func UnescapeLiterals(value any) any {
	return replaceText(value, strings.NewReplacer(escapedStart, expressionStart))
}

func replaceText(value any, replacer *strings.Replacer) any {
	switch typed := value.(type) {
	case string:
		return replacer.Replace(typed)
	case []any:
		items := make([]any, len(typed))
		for i, item := range typed {
			items[i] = replaceText(item, replacer)
		}
		return items
	case map[string]any:
		fields := make(map[string]any, len(typed))
		for key, field := range typed {
			fields[replacer.Replace(key)] = replaceText(field, replacer)
		}
		return fields
	default:
		return value
	}
}

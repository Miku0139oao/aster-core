package provider

import (
	"bytes"
	"strings"
	"unicode/utf8"
)

// rulesParseYAMLFast reads the plain list most rule-sets consist of without
// building a YAML syntax tree:
//
//	# comment
//	payload:
//	  - example.com
//	  - '+.example.org'
//
// The whole buffer is checked before ok is returned as true, so the caller can
// insert rules as they are yielded. Anything that YAML might read differently
// gives ok == false and is left to the full parser, as is an empty list. When ok
// is true, rules yields exactly the strings YAML would decode. They point into
// buf.
func rulesParseYAMLFast(buf []byte) (rules func(yield func([]byte) bool), ok bool) {
	var list []byte // the lines after the head
	indent := -1    // columns before the "-" of every item

	for rest := buf; len(rest) > 0; {
		var line []byte
		line, rest = cutYAMLLine(rest)
		content := bytes.TrimLeft(line, " ")
		if len(content) == 0 {
			continue
		}
		if content[0] == '#' {
			if !isPlainYAMLText(content) {
				return nil, false
			}
			continue
		}
		column := len(line) - len(content)
		if list == nil {
			if column != 0 || !isYAMLListHead(content) || len(rest) == 0 {
				return nil, false
			}
			list = rest
			continue
		}
		if indent < 0 {
			indent = column
		}
		if column != indent || !isSimpleYAMLItem(content) {
			return nil, false
		}
	}
	if indent < 0 {
		return nil, false
	}

	return func(yield func([]byte) bool) {
		for rest := list; len(rest) > 0; {
			var line []byte
			line, rest = cutYAMLLine(rest)
			content := bytes.TrimLeft(line, " ")
			if len(content) == 0 || content[0] == '#' {
				continue
			}
			if !yield(yamlItemValue(content)) {
				return
			}
		}
	}, true
}

// cutYAMLLine splits off the first line of buf. The line comes without its line
// break. A carriage return elsewhere stays in the line and is rejected later.
func cutYAMLLine(buf []byte) (line, rest []byte) {
	line = buf
	if i := bytes.IndexByte(buf, '\n'); i >= 0 {
		line, rest = buf[:i], buf[i+1:]
	}
	if n := len(line); n > 0 && line[n-1] == '\r' {
		line = line[:n-1]
	}
	return line, rest
}

func isYAMLListHead(content []byte) bool {
	switch string(bytes.TrimRight(content, " ")) {
	case "payload:", "rules:":
		return true
	default:
		return false
	}
}

// isSimpleYAMLItem reports whether content, a line without its indentation, is a
// list item that yamlItemValue can read.
func isSimpleYAMLItem(content []byte) bool {
	if len(content) < 2 || content[0] != '-' || content[1] != ' ' {
		return false
	}
	value := bytes.Trim(content[2:], " ")
	if len(value) == 0 {
		return false
	}
	if quote := value[0]; quote == '\'' || quote == '"' {
		if len(value) < 2 || value[len(value)-1] != quote {
			return false
		}
		inner := value[1 : len(value)-1]
		return !bytes.ContainsAny(inner, `'"\`) && isPlainYAMLText(inner)
	}
	return isPlainYAMLScalar(value)
}

// yamlItemValue returns the text of an item isSimpleYAMLItem has accepted.
func yamlItemValue(content []byte) []byte {
	value := bytes.Trim(content[2:], " ")
	if value[0] == '\'' || value[0] == '"' {
		return value[1 : len(value)-1]
	}
	return value
}

// isPlainYAMLScalar reports whether YAML reads the unquoted value as that same
// string. value is not empty and has no surrounding spaces.
func isPlainYAMLScalar(value []byte) bool {
	switch value[0] {
	case '*', ',': // an alias, and an indicator that cannot start a scalar
		return false
	case '-':
		if len(value) == 1 || value[1] == ' ' { // a nested list
			return false
		}
	}
	for i, c := range value {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case strings.IndexByte("._+*,/ -", c) >= 0:
		case c == ':':
			if i == len(value)-1 || value[i+1] == ' ' { // a mapping key
				return false
			}
		default:
			return false
		}
	}
	return !isTypedYAMLScalar(value)
}

// isTypedYAMLScalar reports whether YAML may give the unquoted value a type other
// than string. A null would be dropped from the list; the other types are left to
// the full parser as well rather than relying on how it converts them back.
func isTypedYAMLScalar(value []byte) bool {
	switch string(value) {
	case "null", "Null", "NULL",
		"true", "True", "TRUE", "false", "False", "FALSE",
		".nan", ".NaN", ".NAN",
		".inf", ".Inf", ".INF", "+.inf", "+.Inf", "+.INF", "-.inf", "-.Inf", "-.INF":
		return true
	}
	return isYAMLNumber(value) || isYAMLDate(value)
}

// isYAMLNumber accepts every integer and float of YAML and some malformed ones,
// but no IP address and no domain.
func isYAMLNumber(value []byte) bool {
	if value[0] == '+' || value[0] == '-' {
		value = value[1:]
	}
	if len(value) > 2 && value[0] == '0' && strings.IndexByte("xXoObB", value[1]) >= 0 {
		return containsOnly(value[2:], "0123456789abcdefABCDEF_")
	}
	return containsOnly(value, "0123456789_.eE+-") &&
		bytes.IndexByte(value, '.') == bytes.LastIndexByte(value, '.') &&
		bytes.Count(value, []byte("e"))+bytes.Count(value, []byte("E")) <= 1
}

// isYAMLDate accepts every timestamp of YAML, all of which begin with a year.
func isYAMLDate(value []byte) bool {
	const year = len("2006")
	return len(value) > year && value[year] == '-' &&
		containsOnly(value[:year], "0123456789") &&
		containsOnly(value[year:], "0123456789-:.+ tTZ")
}

func containsOnly(text []byte, characters string) bool {
	for _, c := range text {
		if strings.IndexByte(characters, c) < 0 {
			return false
		}
	}
	return true
}

// isPlainYAMLText reports whether YAML accepts every character of a comment or
// quoted text and sees no line break in it. Tabs and byte order marks are left to
// the full parser too.
func isPlainYAMLText(text []byte) bool {
	for i := 0; i < len(text); {
		if c := text[i]; c < utf8.RuneSelf {
			if c < ' ' || c == 0x7f {
				return false
			}
			i++
			continue
		}
		r, size := utf8.DecodeRune(text[i:])
		switch {
		case r == utf8.RuneError && size == 1: // not UTF-8
			return false
		case r < 0xa0: // control characters including NEL, a line break
			return false
		case r == 0x2028, r == 0x2029: // line breaks
			return false
		case r == 0xfeff, r == 0xfffe, r == 0xffff:
			return false
		}
		i += size
	}
	return true
}

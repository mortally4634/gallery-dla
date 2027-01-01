package main

import (
	"strconv"
	"strings"
)

// rewriteCSS passes every address in a stylesheet to ref and puts the result
// in its place.
func rewriteCSS(src string, ref func(addr string, stylesheet bool) string) string {
	var out strings.Builder
	out.Grow(len(src) + 64)
	atImport, atNamespace := false, false
	i := 0
	for i < len(src) {
		c := src[i]
		switch {
		case c == '/' && strings.HasPrefix(src[i:], "/*"):
			end := strings.Index(src[i+2:], "*/")
			if end < 0 {
				out.WriteString(src[i:])
				return out.String()
			}
			out.WriteString(src[i : i+end+4])
			i += end + 4

		case c == '"' || c == '\'':
			s, n := cssString(src[i:])
			if atImport {
				out.WriteString(`"` + ref(s, true) + `"`)
				atImport = false
			} else {
				out.WriteString(src[i : i+n])
			}
			i += n

		case c == '@':
			rest := src[i:]
			if hasFold(rest, "@import") {
				atImport = true
				out.WriteString(rest[:7])
				i += 7
			} else if hasFold(rest, "@namespace") {
				atNamespace = true
				out.WriteString(rest[:10])
				i += 10
			} else {
				out.WriteByte(c)
				i++
			}

		case (c == 'u' || c == 'U') && hasFold(src[i:], "url(") && (i == 0 || !cssIdent(src[i-1])):
			addr, n := cssURL(src[i:])
			if atNamespace || strings.HasPrefix(addr, "#") || addr == "" {
				out.WriteString(src[i : i+n])
			} else {
				out.WriteString(`url("` + ref(addr, atImport) + `")`)
				atImport = false
			}
			i += n

		default:
			if c == ';' || c == '{' || c == '}' {
				atImport, atNamespace = false, false
			}
			out.WriteByte(c)
			i++
		}
	}
	return out.String()
}

func hasFold(s, prefix string) bool {
	return len(s) >= len(prefix) && strings.EqualFold(s[:len(prefix)], prefix)
}

func cssIdent(c byte) bool {
	return c == '-' || c == '_' || c >= 0x80 || c >= '0' && c <= '9' || c|0x20 >= 'a' && c|0x20 <= 'z'
}

// cssString reads a quoted string and returns its value and source length.
func cssString(s string) (string, int) {
	for i := 1; i < len(s); i++ {
		switch s[i] {
		case '\\':
			i++
		case s[0]:
			return cssUnescape(s[1:i]), i + 1
		case '\n':
			return cssUnescape(s[1:i]), i
		}
	}
	return cssUnescape(s[1:]), len(s)
}

// cssURL reads a url(...) token and returns its address and source length.
func cssURL(s string) (string, int) {
	i := 4
	for i < len(s) && strings.IndexByte(" \t\r\n\f", s[i]) >= 0 {
		i++
	}
	if i < len(s) && (s[i] == '"' || s[i] == '\'') {
		addr, n := cssString(s[i:])
		end := strings.IndexByte(s[i+n:], ')')
		if end < 0 {
			return addr, len(s)
		}
		return addr, i + n + end + 1
	}
	for j := i; j < len(s); j++ {
		switch s[j] {
		case '\\':
			j++
		case ')':
			return cssUnescape(strings.TrimSpace(s[i:j])), j + 1
		}
	}
	return "", len(s)
}

func cssUnescape(s string) string {
	if strings.IndexByte(s, '\\') < 0 {
		return s
	}
	var out strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' || i+1 == len(s) {
			out.WriteByte(s[i])
			continue
		}
		i++
		j := i
		for j < len(s) && j < i+6 && strings.IndexByte("0123456789abcdefABCDEF", s[j]) >= 0 {
			j++
		}
		if j == i {
			if s[i] != '\n' {
				out.WriteByte(s[i])
			}
			continue
		}
		n, _ := strconv.ParseUint(s[i:j], 16, 32)
		out.WriteRune(rune(n))
		if j < len(s) && (s[j] == ' ' || s[j] == '\n' || s[j] == '\t') {
			j++
		}
		i = j - 1
	}
	return out.String()
}

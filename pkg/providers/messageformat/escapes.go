package messageformat

import (
	"strconv"
	"strings"
)

// UnescapeMarkdownText removes one layer of CommonMark punctuation escaping
// from ordinary text before sending it to a transport that does not parse
// Markdown escapes. Preserve code fragments and literal backslashes; globally
// removing backslashes would corrupt paths, snippets and intentionally escaped
// characters. This does not otherwise render or remove Markdown formatting.
func UnescapeMarkdownText(markdown string) string {
	prefix := "LOOMESCAPECODETOKEN"
	for strings.Contains(markdown, prefix) {
		prefix += "X"
	}
	var fragments []string
	protect := func(fragment string) string {
		token := prefix + strconv.Itoa(len(fragments)) + "END"
		fragments = append(fragments, fragment)
		return token
	}
	out := fencedCodePattern.ReplaceAllStringFunc(markdown, protect)
	out = inlineCodePattern.ReplaceAllStringFunc(out, protect)
	var text strings.Builder
	text.Grow(len(out))
	for i := 0; i < len(out); i++ {
		if out[i] == '\\' && i+1 < len(out) &&
			strings.ContainsRune("!\"#$%&'()*+,-./:;<=>?@[\\]^_`{|}~", rune(out[i+1])) {
			i++
		}
		text.WriteByte(out[i])
	}
	out = text.String()
	for i, fragment := range fragments {
		out = strings.ReplaceAll(out, prefix+strconv.Itoa(i)+"END", fragment)
	}
	return out
}

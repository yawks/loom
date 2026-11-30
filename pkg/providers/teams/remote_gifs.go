package teams

import (
	stdhtml "html"
	"io"
	"net/url"
	"strings"

	"golang.org/x/net/html"
)

// Keep native externally hosted GIFs as canonical Markdown images, rather than
// attachments: attachments use authenticated backend downloads and disk caches,
// whereas these media must continue to load directly from their original URLs.
func teamsRemoteGIFMarkdown(content string) string {
	if !strings.Contains(content, "http://schema.skype.com/Giphy") {
		return content
	}
	tokenizer := html.NewTokenizer(strings.NewReader(content))
	var out strings.Builder
	for {
		kind := tokenizer.Next()
		if kind == html.ErrorToken {
			if tokenizer.Err() != io.EOF {
				return content
			}
			return out.String()
		}
		raw := string(tokenizer.Raw())
		if kind != html.StartTagToken && kind != html.SelfClosingTagToken {
			out.WriteString(raw)
			continue
		}
		token := tokenizer.Token()
		var source, alt, itemType string
		for _, attribute := range token.Attr {
			switch attribute.Key {
			case "src":
				source = attribute.Val
			case "alt":
				alt = attribute.Val
			case "itemtype":
				itemType = attribute.Val
			}
		}
		parsed, err := url.Parse(source)
		if token.Data != "img" || itemType != "http://schema.skype.com/Giphy" ||
			err != nil || parsed.Scheme != "https" || parsed.Host == "" || parsed.User != nil {
			out.WriteString(raw)
			continue
		}
		alt = strings.NewReplacer("[", " ", "]", " ", "\\", " ", "\r", " ", "\n", " ").Replace(alt)
		if strings.TrimSpace(alt) == "" {
			alt = "GIF"
		}
		out.WriteString(stdhtml.EscapeString("![" + alt + "](" + source + ")"))
	}
}

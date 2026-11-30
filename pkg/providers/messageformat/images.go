package messageformat

import (
	"html"
	"net/url"
	"regexp"
	"strings"
)

var imagePattern = regexp.MustCompile(`!\[([^\]\n]*)\]\((https?://(?:[^()\s]|\([^()\s]*\))+)\)`)
var codeOrImagePattern = regexp.MustCompile("(?s)```[^\\n`]*\\n.*?\\n?```|`[^`\\n]+`|" + imagePattern.String())

// RemoteImagesAsLinks is the no-upload fallback for providers that cannot embed
// externally hosted media. The canonical Markdown stays in Loom; only the wire
// representation changes. Never download or re-host an external catalogue GIF.
func RemoteImagesAsLinks(markdown string) string {
	return codeOrImagePattern.ReplaceAllStringFunc(markdown, func(fragment string) string {
		if !strings.HasPrefix(fragment, "![") {
			return fragment
		}
		parts := imagePattern.FindStringSubmatch(fragment)
		return html.UnescapeString(parts[2])
	})
}

func teamsRemoteImage(markdown string) string {
	parts := imagePattern.FindStringSubmatch(markdown)
	target := html.UnescapeString(parts[2])
	parsed, err := url.Parse(target)
	if err != nil || parsed.Host == "" || parsed.User != nil {
		return html.EscapeString(target)
	}
	attributes := ""
	if strings.HasSuffix(strings.ToLower(parsed.Path), ".gif") {
		// Teams' native remotely hosted GIF shape; no AMS/OneDrive upload.
		attributes = ` itemtype="http://schema.skype.com/Giphy" height="250"`
	}
	return `<img src="` + html.EscapeString(target) + `" alt="` + html.EscapeString(html.UnescapeString(parts[1])) + `"` + attributes + `>`
}

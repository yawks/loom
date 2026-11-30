package messageformat

import (
	"strings"
	"testing"
)

func TestRemoteGIFTeamsHTML(t *testing.T) {
	input := `Hello ![Happy & "hi"](https://media1.giphy.com/media/id/giphy.gif?cid=abc&rid=giphy.gif)`
	got := TeamsHTML(input)
	want := `Hello <img src="https://media1.giphy.com/media/id/giphy.gif?cid=abc&amp;rid=giphy.gif" alt="Happy &amp; &#34;hi&#34;" itemtype="http://schema.skype.com/Giphy" height="250">`
	if got != want {
		t.Fatalf("TeamsHTML GIF = %q, want %q", got, want)
	}
	encoded := `![GIF](https://media1.giphy.com/media/id/giphy.gif?x=&#40;ok&#41;&amp;rid=gif)`
	if got := TeamsHTML(encoded); !strings.Contains(got, `?x=(ok)&amp;rid=gif"`) {
		t.Fatalf("media URL did not survive entity decoding: %s", got)
	}
	parentheses := `![GIF](https://media1.giphy.com/media/id/giphy.gif?x=(ok)&rid=gif)`
	if got := RemoteImagesAsLinks(parentheses); got != "https://media1.giphy.com/media/id/giphy.gif?x=(ok)&rid=gif" {
		t.Fatalf("media URL lost its parentheses: %s", got)
	}
}

func TestRemoteGIFProviderFallbacks(t *testing.T) {
	input := "Hello ![Happy](https://media.giphy.com/id/giphy.gif?cid=abc&rid=gif)"
	want := "Hello https://media.giphy.com/id/giphy.gif?cid=abc&rid=gif"
	for name, format := range map[string]func(string) string{
		"slack": Slack, "whatsapp": WhatsApp, "googlechat": GoogleChat,
		"plain": PlainText, "remote images only": RemoteImagesAsLinks,
	} {
		t.Run(name, func(t *testing.T) {
			if got := format(input); got != want {
				t.Fatalf("fallback = %q, want %q", got, want)
			}
		})
	}
}

func TestRemoteGIFDoesNotInterpretCodeOrInjectHTML(t *testing.T) {
	code := "`![GIF](https://example.com/image.gif)`"
	if got := RemoteImagesAsLinks(code); got != code {
		t.Fatalf("inline code changed: %q", got)
	}
	fenced := "```\n![GIF](https://example.com/image.gif)\n```"
	if got := RemoteImagesAsLinks(fenced); got != fenced {
		t.Fatalf("fenced code changed: %q", got)
	}
	if got := TeamsHTML(code + "\n" + fenced); strings.Contains(got, "<img") {
		t.Fatalf("code interpreted as an image: %s", got)
	}
	if got := TeamsHTML(`![<script>](https://example.com/image.gif?x="onerror="bad)`); strings.Contains(got, `src="https://example.com/image.gif?x="`) || strings.Contains(got, "<script>") {
		t.Fatalf("HTML injection: %s", got)
	}
}

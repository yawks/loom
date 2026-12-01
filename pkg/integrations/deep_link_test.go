package integrations

import (
	"net/url"
	"strings"
	"testing"
)

func TestBuildURLRoundTrip(t *testing.T) {
	prompt := "Réponds à ce message :\n\nJeudi à 14 h ? & q=autre # 🎉 + 50% \"$(touch /tmp/no)\""
	for _, test := range []struct{ id, host string }{
		{"claude-desktop", "claude.ai"},
		{"claude-code", "code"},
	} {
		t.Run(test.id, func(t *testing.T) {
			raw, err := BuildURL(test.id, prompt)
			if err != nil {
				t.Fatal(err)
			}
			u, err := url.Parse(raw)
			if err != nil {
				t.Fatal(err)
			}
			if u.Scheme != "claude" || u.Host != test.host || u.Path != "/new" || u.Query().Get("q") != prompt || len(u.Query()) != 1 || u.Fragment != "" {
				t.Fatalf("incorrect destination or prompt encoding: %#v", u)
			}
		})
	}
}

func TestConnectionsCatalog(t *testing.T) {
	connections := Connections()
	if len(connections) != 2 {
		t.Fatalf("expected chat and code destinations, got %d", len(connections))
	}
	seen := make(map[string]bool)
	for _, connection := range connections {
		if seen[connection.ID] || connection.Name == "" || connection.MaxPromptChars != MaxPromptChars {
			t.Fatalf("invalid catalog entry: %#v", connection)
		}
		seen[connection.ID] = true
		if _, err := BuildURL(connection.ID, "hello"); err != nil {
			t.Fatal(err)
		}
	}
}

func TestBuildURLValidation(t *testing.T) {
	for _, test := range []struct{ id, prompt string }{
		{"", "hello"},
		{"https://example.com", "hello"},
		{"claude-desktop", " \n"},
		{"claude-desktop", string([]byte{0xff})},
		{"claude-desktop", strings.Repeat("x", MaxPromptChars+1)},
		{"claude-desktop", strings.Repeat("😀", MaxPromptChars/2+1)},
		{"claude-code", " \n"},
		{"claude-code", string([]byte{0xff})},
		{"claude-code", strings.Repeat("x", MaxPromptChars+1)},
		{"claude-code", strings.Repeat("😀", MaxPromptChars/2+1)},
	} {
		if _, err := BuildURL(test.id, test.prompt); err == nil {
			t.Errorf("expected validation failure for %q (%d bytes)", test.id, len(test.prompt))
		}
	}
	for _, connection := range Connections() {
		for _, prompt := range []string{strings.Repeat("é", MaxPromptChars), strings.Repeat("😀", MaxPromptChars/2)} {
			if _, err := BuildURL(connection.ID, prompt); err != nil {
				t.Fatal(err)
			}
		}
	}
}

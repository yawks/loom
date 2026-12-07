package messageformat

import "testing"

func TestUnescapeMarkdownText(t *testing.T) {
	tests := []struct{ name, input, want string }{
		{"escaped URL", `https://www.allocine.fr/film/fichefilm\_gen\_cfilm=285584.html`, "https://www.allocine.fr/film/fichefilm_gen_cfilm=285584.html"},
		{"unchanged URL", "https://www.allocine.fr/film/fichefilm_gen_cfilm=285584.html", "https://www.allocine.fr/film/fichefilm_gen_cfilm=285584.html"},
		{"multiple URLs and punctuation", "Voir https://one.test/a\\_b?q=x&v=y\nhttps://two.test/c\\_d.", "Voir https://one.test/a_b?q=x&v=y\nhttps://two.test/c_d."},
		{"escaped punctuation", `literal \*stars\* and \[brackets\]`, "literal *stars* and [brackets]"},
		{"literal slash before underscore", `literal \\\_`, `literal \_`},
		{"unrelated backslashes", `C:\Users\Alice\notes and \n and \é`, `C:\Users\Alice\notes and \n and \é`},
		{"inline code", "`literal \\_ and \\\\` outside\\_", "`literal \\_ and \\\\` outside_"},
		{"code block", "```text\nliteral \\_ and \\\n```\noutside\\_", "```text\nliteral \\_ and \\\n```\noutside_"},
		{"trailing backslash", "text\\", "text\\"},
		{"formatting unchanged", "**bold** and [link](https://one.test/a\\_b)", "**bold** and [link](https://one.test/a_b)"},
		{"token collision", "LOOMESCAPECODETOKEN0END `\\_` outside\\_", "LOOMESCAPECODETOKEN0END `\\_` outside_"},
		{"empty", "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := UnescapeMarkdownText(tt.input); got != tt.want {
				t.Fatalf("UnescapeMarkdownText(%q) = %q, want %q", tt.input, got, tt.want)
			}
		})
	}
}

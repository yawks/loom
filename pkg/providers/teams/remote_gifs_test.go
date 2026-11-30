package teams

import (
	"strings"
	"testing"

	"Loom/pkg/providers/messageformat"
	"go.mau.fi/mautrix-teams/pkg/msteams"
)

func TestRemoteGIFRemainsAnExternalImageAfterTeamsRoundTrip(t *testing.T) {
	client, err := msteams.NewClient(msteams.ClientConfig{UserMRI: "8:orgid:self"})
	if err != nil {
		t.Fatal(err)
	}
	input := `Hello ![Happy](https://media1.giphy.com/media/id/giphy.gif?cid=abc&amp;rid=giphy.gif)`
	content := msteams.MatrixToTeamsHTML(messageformat.TeamsHTML(input))
	if !strings.Contains(content, `itemtype="http://schema.skype.com/Giphy"`) {
		t.Fatalf("not sent in native remote GIF format: %s", content)
	}
	message := NewProvider().toModelMessage(client, msteams.Message{
		ID: "gif", Content: content, ContentType: "html",
	}, "room")
	if message.Attachments != "" && message.Attachments != "[]" {
		t.Fatalf("remote GIF entered attachment download/cache pipeline: %s", message.Attachments)
	}
	if got := messageformat.TeamsHTML(message.Body); got != messageformat.TeamsHTML(input) {
		t.Fatalf("GIF changed on round trip:\nbody: %s\nHTML: %s\nwant: %s", message.Body, got, content)
	}
}

func TestRemoteGIFInReplyPreviewIsNotDisplayedAsMessageContent(t *testing.T) {
	client, err := msteams.NewClient(msteams.ClientConfig{UserMRI: "8:orgid:self"})
	if err != nil {
		t.Fatal(err)
	}
	content := `<blockquote itemtype="http://schema.skype.com/Reply" itemid="parent"><img src="https://media.giphy.com/quoted.gif" itemtype="http://schema.skype.com/Giphy"></blockquote>Reply`
	message := NewProvider().toModelMessage(client, msteams.Message{Content: content, ContentType: "html"}, "room")
	if strings.Contains(message.Body, "quoted.gif") || strings.Contains(message.Attachments, "quoted.gif") {
		t.Fatalf("quoted GIF leaked into reply: %+v", message)
	}
}

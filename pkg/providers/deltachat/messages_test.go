package deltachat

import (
	"context"
	"errors"
	"testing"

	"Loom/pkg/core"
	dc "github.com/chatmail/rpc-client-go/v2/deltachat"
)

func TestSendPreservesURLUnderscoresOnEverySendPath(t *testing.T) {
	const input = `https://www.allocine.fr/film/fichefilm\_gen\_cfilm=285584.html`
	const want = "https://www.allocine.fr/film/fichefilm_gen_cfilm=285584.html"
	for _, mode := range []string{"text", "reply", "attachment"} {
		t.Run(mode, func(t *testing.T) {
			p := newTestProvider()
			p.ctx = context.Background()
			p.directory = t.TempDir()
			p.account = 7
			sends := 0
			f := &fakeTransport{handle: func(method string, params []any) (any, error) {
				switch method {
				case "get_chatlist_items_by_entries":
					return map[string]any{"10": &dc.ChatListItemFetchResultChatListItem{Id: 10, IsEncrypted: true}}, nil
				case "get_message":
					if params[1] == uint32(40) {
						return dc.Message{Id: 40, ChatId: 10}, nil
					}
					// Also exercise the post-send fallback body.
					return nil, errors.New("post-send lookup unavailable")
				case "send_msg":
					sends++
					data := params[2].(dc.MessageData)
					if data.Text == nil || *data.Text != want {
						t.Fatalf("wire text = %q, want %q", ptrValue(data.Text), want)
					}
					if mode == "reply" && (data.QuotedMessageId == nil || *data.QuotedMessageId != 40) {
						t.Fatal("quoted message lost")
					}
					if mode == "attachment" && data.File == nil {
						t.Fatal("attachment lost")
					}
					return uint32(42), nil
				default:
					t.Fatalf("unexpected method %s", method)
					return nil, nil
				}
			}}
			p.rpc = &dc.Rpc{Context: p.ctx, Transport: f}
			if mode == "reply" {
				m, err := p.SendReply(p.convID(10), input, p.msgID(40))
				if err != nil || m.Body != want {
					t.Fatalf("reply = %+v, error = %v", m, err)
				}
			} else {
				var file *core.Attachment
				if mode == "attachment" {
					file = &core.Attachment{FileName: "test.txt", Data: []byte("test")}
				}
				m, err := p.SendMessage(p.convID(10), input, file, nil)
				if err != nil || m.Body != want {
					t.Fatalf("message = %+v, error = %v", m, err)
				}
			}
			if sends != 1 {
				t.Fatalf("send count = %d, want 1", sends)
			}
		})
	}
}

package teams

import (
	"Loom/pkg/core"
	"Loom/pkg/db"
	"Loom/pkg/models"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/glebarez/sqlite"
	"go.mau.fi/mautrix-teams/pkg/msteams"
	"gorm.io/gorm"
)

func TestPrepareFileMessageUsesSharedFileCardForAudioAndDocuments(t *testing.T) {
	for _, tc := range []struct {
		name, mime string
		failShare  bool
	}{
		{"demo_elevenlabs.mp3", "audio/mpeg", false},
		{"recording.wav", "audio/wav", false},
		{"report.pdf", "application/pdf", false},
		{"denied.mp3", "audio/mpeg", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			database, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
			if err != nil {
				t.Fatal(err)
			}
			previous := db.DB
			db.DB = database
			t.Cleanup(func() { db.DB = previous; sqlDB, _ := database.DB(); _ = sqlDB.Close() })
			if err := database.AutoMigrate(&models.Conversation{}, &models.Message{}, &models.Reaction{}); err != nil {
				t.Fatal(err)
			}
			const threadID = "19:meeting_test@thread.v2"
			const nsConvID = "teams-own::" + threadID
			for _, row := range []models.Message{
				{ProtocolConvID: nsConvID, ProtocolMsgID: "seed", Attachments: "[]", IsFromMe: true},
				{ProtocolConvID: "teams-other::foreign", ProtocolMsgID: "foreign", Attachments: "[]", IsFromMe: true},
			} {
				if err := database.Create(&row).Error; err != nil {
					t.Fatal(err)
				}
			}

			var baseURL string
			var shared, sent bool
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.URL.Path == "/token":
					_, _ = io.WriteString(w, `{"access_token":"sharepoint-token","expires_in":3600}`)
				case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/messages/seed"):
					files, _ := json.Marshal([]any{map[string]any{
						"fileName": "seed.pdf", "itemid": "seed-file",
						"fileInfo": map[string]string{"siteUrl": baseURL + "/personal/me", "fileUrl": baseURL + "/personal/me/Documents/seed.pdf"},
					}})
					_ = json.NewEncoder(w).Encode(map[string]any{"id": "seed", "properties": map[string]any{"files": string(files)}})
				case strings.HasSuffix(r.URL.Path, "/_api/SP.UserProfiles.PeopleManager/GetMyProperties"):
					_ = json.NewEncoder(w).Encode(map[string]any{"d": map[string]string{"PersonalUrl": baseURL + "/personal/me/"}})
				case r.URL.Path == "/v1/threads/"+threadID:
					_, _ = io.WriteString(w, `{"members":[{"mri":"8:orgid:me","email":"me@example.com"},{"mri":"8:orgid:alice","email":"alice@example.com"},{"mri":"8:orgid:bob","email":"bob@example.com"}]}`)
				case strings.HasSuffix(r.URL.Path, "/_api/contextinfo"):
					_, _ = io.WriteString(w, `{"d":{"GetContextWebInformation":{"FormDigestValue":"digest"}}}`)
				case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "GetFolderByServerRelativeUrl('/personal/me/Documents/Microsoft Teams Chat Files')"):
					_, _ = io.WriteString(w, `{"d":{"Exists":true}}`)
				case strings.Contains(r.URL.Path, "/Files/Add"):
					data, _ := io.ReadAll(r.Body)
					if string(data) != "file-bytes" || !strings.Contains(r.URL.Path, tc.name) ||
						!strings.Contains(r.URL.Path, "/Documents/Microsoft Teams Chat Files')") {
						t.Errorf("incorrect uploaded file %s: %q", r.URL, data)
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"d": map[string]string{
						"UniqueId": "file-id", "ListId": "list-id", "Name": tc.name,
						"ServerRelativeUrl": "/personal/me/Documents/Microsoft Teams Chat Files/" + tc.name,
					}})
				case strings.HasSuffix(r.URL.Path, "/_api/SP.Web.ShareObject"):
					var body struct {
						People string `json:"peoplePickerInput"`
					}
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Error(err)
					}
					var people []map[string]string
					if err := json.Unmarshal([]byte(body.People), &people); err != nil {
						t.Error(err)
					}
					want := []map[string]string{{"Key": "alice@example.com"}, {"Key": "bob@example.com"}}
					if !reflect.DeepEqual(people, want) {
						t.Errorf("shared recipients = %v, want %v", people, want)
					}
					if tc.failShare {
						_, _ = io.WriteString(w, `{"d":{"ShareObject":{"ErrorMessage":"permission denied"}}}`)
						return
					}
					shared = true
					_, _ = io.WriteString(w, `{"d":{"ShareObject":{}}}`)
				case strings.HasSuffix(r.URL.Path, "/ShareLink"):
					_ = json.NewEncoder(w).Encode(map[string]any{"sharingLinkInfo": map[string]string{"Url": baseURL + "/shared", "ShareId": "share-id"}})
				case strings.Contains(r.URL.Path, "/_api/v2.0/shares/"):
					_, _ = io.WriteString(w, `{"id":"drive-item","parentReference":{"driveId":"drive"},"sharepointIds":{"siteId":"site","webId":"web","listId":"list"}}`)
				case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/messages"):
					if !shared {
						t.Error("message posted before granting participants access")
					}
					var body struct {
						Content    string         `json:"content"`
						Properties map[string]any `json:"properties"`
					}
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Error(err)
					}
					if strings.Contains(body.Content, "URIObject") || strings.Contains(body.Content, "/views/original") {
						t.Errorf("raw AMS link sent: %q", body.Content)
					}
					files, _ := body.Properties["files"].(string)
					if !strings.Contains(files, fmt.Sprintf(`"fileName":%q`, tc.name)) ||
						!strings.Contains(files, `"shareUrl":"`+baseURL+`/shared"`) || body.Properties["formatVariant"] != "TEAMS" {
						t.Errorf("missing native shared-file card: %+v", body)
					}
					sent = true
					_, _ = io.WriteString(w, `{"OriginalArrivalTime":1795541301634}`)
				default:
					t.Errorf("unexpected request (foreign-provider fetch or AMS upload): %s %s", r.Method, r.URL)
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			baseURL = srv.URL
			client, err := msteams.NewClient(msteams.ClientConfig{
				TenantID: "tenant", UserMRI: "8:orgid:me", SkypeToken: "skype", RefreshToken: "refresh",
				Endpoints: msteams.Endpoints{ChatSvcBase: baseURL, AMSBase: baseURL, TokenURL: baseURL + "/token"},
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = client.Close() })
			p := NewProvider()
			p.instance, p.client = "teams-own", client
			opts := msteams.SendOptions{}
			content, attachment, err := p.prepareFileMessage(client, threadID, &core.Attachment{
				FileName: tc.name, MimeType: tc.mime, Data: []byte("file-bytes"),
			}, "", &opts)
			if tc.failShare {
				if err == nil || !strings.Contains(err.Error(), "permission denied") || sent {
					t.Fatalf("failed sharing must prevent send: err=%v sent=%v", err, sent)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, err := client.SendMessage(context.Background(), threadID, content, opts); err != nil {
				t.Fatal(err)
			}
			if !sent || attachment.URL != baseURL+"/shared" || attachment.MimeType != tc.mime {
				t.Fatalf("incorrect sent attachment: %+v, sent=%v", attachment, sent)
			}
		})
	}
}

func TestPrepareFileMessageSharesInlineMediaWithDestination(t *testing.T) {
	for _, tc := range []struct {
		name, mime, kind string
	}{
		{"photo.jpg", "image/jpeg", "image"},
		{"clip.mp4", "video/mp4", "video"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const threadID = "19:meeting_test@thread.v2"
			var permissions map[string][]string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodPost && r.URL.Path == "/v1/objects":
					var body struct {
						Permissions map[string][]string `json:"permissions"`
					}
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Error(err)
					}
					permissions = body.Permissions
					_, _ = io.WriteString(w, `{"id":"object-id"}`)
				case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/v1/objects/object-id/content/"):
					w.WriteHeader(http.StatusCreated)
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL)
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			client, err := msteams.NewClient(msteams.ClientConfig{
				UserMRI: "8:orgid:me", SkypeToken: "skype",
				Endpoints: msteams.Endpoints{AMSBase: srv.URL},
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = client.Close() })
			p := NewProvider()
			p.instance = "teams-own"
			opts := msteams.SendOptions{}
			content, attachment, err := p.prepareFileMessage(client, threadID, &core.Attachment{
				FileName: tc.name, MimeType: tc.mime, Data: []byte("media"),
			}, "<p>Caption</p>", &opts)
			if err != nil {
				t.Fatal(err)
			}
			want := map[string][]string{"8:orgid:me": {"read"}, threadID: {"read"}}
			if !reflect.DeepEqual(permissions, want) {
				t.Fatalf("incorrect destination permissions: %v", permissions)
			}
			if len(opts.SharedFiles) != 0 || opts.ContentType != "html" || attachment.Type != tc.kind ||
				!strings.Contains(content, "<p>Caption</p>") || !strings.Contains(content, attachment.URL) {
				t.Fatalf("incorrect inline message: %s, %+v, %+v", content, attachment, opts)
			}
		})
	}
}

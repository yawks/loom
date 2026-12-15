package matrix

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"Loom/pkg/core"
)

func TestRequiresReauthenticationFromServerResponse(t *testing.T) {
	for _, status := range []int{401, 403, 429, 503} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(status)
				_, _ = w.Write([]byte(`{"errcode":"M_UNKNOWN_TOKEN"}`))
			}))
			defer server.Close()
			p := NewProvider()
			if err := p.Init(core.ProviderConfig{"homeserver": server.URL, "access_token": "expired"}); err != nil {
				t.Fatal(err)
			}
			err := p.do(context.Background(), http.MethodGet, "/account/whoami", nil, nil, nil)
			if err == nil {
				t.Fatal("expected server error")
			}
			if got := p.RequiresReauthentication(fmt.Errorf("authenticate: %w", err)); got != (status == 401) {
				t.Fatalf("RequiresReauthentication = %v", got)
			}
		})
	}
}

package caddy

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestLoadSendsFullConfig(t *testing.T) {
	var body map[string]any
	admin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/load" {
			http.Error(w, "unexpected", 400)
			return
		}
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &body)
	}))
	defer admin.Close()

	r := New(admin.URL, "caddy:2019", Route{Host: "paas.example.com", Upstream: "minipaas:8080"}, "acme", "me@example.com")
	err := r.Load(context.Background(), []Route{{Host: "hello.paas.example.com", Upstream: "mp-hello-v2:8080"}})
	if err != nil {
		t.Fatal(err)
	}
	s, _ := json.Marshal(body)
	for _, want := range []string{
		`"admin":{"listen":"0.0.0.0:2019","origins":["caddy:2019"]}`,
		`"host":["hello.paas.example.com"]`,
		`"dial":"mp-hello-v2:8080"`,
		`"subjects":["paas.example.com","hello.paas.example.com"]`,
		`"email":"me@example.com"`,
		`"listen":[":443"]`,
	} {
		if !strings.Contains(string(s), want) {
			t.Errorf("config lacks %s\n%s", want, s)
		}
	}
}

func TestLoadReportsCaddyError(t *testing.T) {
	admin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":"bad config"}`, http.StatusBadRequest)
	}))
	defer admin.Close()
	r := New(admin.URL, "caddy:2019", Route{Host: "localhost", Upstream: "minipaas:8080"}, "off", "")
	if err := r.Load(context.Background(), nil); err == nil || !strings.Contains(err.Error(), "bad config") {
		t.Fatalf("want caddy error surfaced, got %v", err)
	}
}

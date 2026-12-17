package handler

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yanchen184/wez-html/internal/kv"
	"github.com/yanchen184/wez-html/internal/meta"
)

const testPublishSecret = "test-publish-secret"

func newPublishServer(t *testing.T) (*Server, *http.ServeMux, string) {
	t.Helper()
	root := t.TempDir()
	s := New(root, "http://x", []byte(`<head>`+viewerMetaTag+`</head>`), "")
	s.PublishSecret = testPublishSecret
	mux := http.NewServeMux()
	s.Routes(mux)
	return s, mux, root
}

func postPublish(t *testing.T, mux *http.ServeMux, secret string, body map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	b, _ := json.Marshal(body)
	req := httptest.NewRequest("POST", "/api/publish", bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	if secret != "" {
		req.Header.Set("X-Publish-Secret", secret)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

func readIndex(t *testing.T, root, site string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, site, "index.html"))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestPublishRejectsBadSecret(t *testing.T) {
	_, mux, root := newPublishServer(t)
	for _, secret := range []string{"", "wrong"} {
		rec := postPublish(t, mux, secret, map[string]string{"site": "p1", "identity": "alice", "html": "<p>x</p>"})
		if rec.Code != 401 {
			t.Fatalf("secret %q: want 401, got %d", secret, rec.Code)
		}
	}
	if _, err := os.Stat(filepath.Join(root, "p1")); !os.IsNotExist(err) {
		t.Fatalf("site must not be created on 401")
	}
	req := httptest.NewRequest("GET", "/api/publish/check?site=p1&identity=alice", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != 401 {
		t.Fatalf("check without secret: want 401, got %d", rec.Code)
	}
}

func TestPublishNotMountedWithoutSecret(t *testing.T) {
	s := New(t.TempDir(), "http://x", nil, "")
	mux := http.NewServeMux()
	s.Routes(mux)
	rec := postPublish(t, mux, "anything", map[string]string{"site": "p1", "identity": "alice", "html": "<p>x</p>"})
	if rec.Code == 200 {
		t.Fatalf("publish must not succeed when PublishSecret is empty")
	}
}

func TestPublishCreatesSiteWithSource(t *testing.T) {
	s, mux, root := newPublishServer(t)
	rec := postPublish(t, mux, testPublishSecret, map[string]string{
		"site": "p1", "identity": "alice", "project_name": "會議室", "html": "<p>v1</p>",
	})
	if rec.Code != 200 {
		t.Fatalf("want 200, got %d (%s)", rec.Code, rec.Body.String())
	}
	var resp struct {
		URL     string `json:"url"`
		Updated bool   `json:"updated"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	if resp.URL != "http://x/p1/" || resp.Updated {
		t.Fatalf("bad response: %s", rec.Body.String())
	}
	if got := readIndex(t, root, "p1"); got != "<p>v1</p>" {
		t.Fatalf("index.html = %q", got)
	}
	m, err := meta.Load(root, "p1")
	if err != nil {
		t.Fatal(err)
	}
	if m.Uploader != "alice" || m.Source != meta.SourceOpenUI || m.ProjectName != "會議室" {
		t.Fatalf("bad meta: %+v", m)
	}
	sites := s.collectSites()
	if len(sites) != 1 || sites[0].Source != meta.SourceOpenUI {
		t.Fatalf("site summary source: %+v", sites)
	}
}

func TestPublishOtherOwnersSiteForbidden(t *testing.T) {
	s, mux, root := newPublishServer(t)
	seedSite(t, s, "bobsite", "bob", "<p>bob</p>")
	rec := postPublish(t, mux, testPublishSecret, map[string]string{"site": "bobsite", "identity": "alice", "html": "<p>alice</p>"})
	if rec.Code != 403 {
		t.Fatalf("want 403, got %d (%s)", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"owner":"bob"`) {
		t.Fatalf("403 body should name owner: %s", rec.Body.String())
	}
	if got := readIndex(t, root, "bobsite"); got != "<p>bob</p>" {
		t.Fatalf("other owner's site changed: %q", got)
	}
}

func TestPublishOwnSiteUpdatesAndKeepsKV(t *testing.T) {
	_, mux, root := newPublishServer(t)
	if rec := postPublish(t, mux, testPublishSecret, map[string]string{"site": "p1", "identity": "alice", "html": "<p>v1</p>"}); rec.Code != 200 {
		t.Fatalf("first publish: %d", rec.Code)
	}
	if _, err := kv.Put(filepath.Join(root, "p1"), "votes", strings.NewReader(`{"n":3}`)); err != nil {
		t.Fatal(err)
	}
	rec := postPublish(t, mux, testPublishSecret, map[string]string{"site": "p1", "identity": "alice", "html": "<p>v2</p>"})
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"updated":true`) {
		t.Fatalf("update: %d %s", rec.Code, rec.Body.String())
	}
	if got := readIndex(t, root, "p1"); got != "<p>v2</p>" {
		t.Fatalf("index.html = %q", got)
	}
	if b, err := kv.Get(filepath.Join(root, "p1"), "votes"); err != nil || string(b) != `{"n":3}` {
		t.Fatalf("KV lost on update: %s %v", b, err)
	}
}

func TestPublishCheck(t *testing.T) {
	s, mux, _ := newPublishServer(t)
	seedSite(t, s, "bobsite", "bob", "<p>bob</p>")
	cases := map[string]string{
		"/api/publish/check?site=bobsite&identity=bob":   `"status":"mine"`,
		"/api/publish/check?site=bobsite&identity=alice": `"status":"taken"`,
		"/api/publish/check?site=nobody&identity=alice":  `"status":"free"`,
	}
	for url, want := range cases {
		req := httptest.NewRequest("GET", url, nil)
		req.Header.Set("X-Publish-Secret", testPublishSecret)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), want) {
			t.Fatalf("%s: %d %s", url, rec.Code, rec.Body.String())
		}
	}
}

func TestPublishValidatesInput(t *testing.T) {
	_, mux, _ := newPublishServer(t)
	bad := []map[string]string{
		{"site": "Bad Name", "identity": "alice", "html": "<p>x</p>"},
		{"site": "p1", "identity": "a l", "html": "<p>x</p>"},
		{"site": "p1", "identity": "alice", "html": "  "},
	}
	for _, body := range bad {
		if rec := postPublish(t, mux, testPublishSecret, body); rec.Code != 400 {
			t.Fatalf("%v: want 400, got %d", body, rec.Code)
		}
	}
}

func TestSourceDerivedForLegacyMeta(t *testing.T) {
	if got := (&meta.Meta{Src: "generated"}).SourceOrDerived(); got != meta.SourceGenerated {
		t.Fatalf("generated: %s", got)
	}
	if got := (&meta.Meta{Src: "a.html"}).SourceOrDerived(); got != meta.SourceUpload {
		t.Fatalf("upload: %s", got)
	}
}

func TestSaveHTMLKeepsSource(t *testing.T) {
	_, mux, root := newPublishServer(t)
	postPublish(t, mux, testPublishSecret, map[string]string{"site": "p1", "identity": "alice", "html": "<p>v1</p>"})
	rec := doJSON(t, mux, "POST", "/api/save-html", map[string]string{"site": "p1", "identity": "alice", "html": "<p>edited</p>"})
	if rec.Code != 200 {
		t.Fatalf("save-html: %d", rec.Code)
	}
	m, _ := meta.Load(root, "p1")
	if m.Source != meta.SourceOpenUI {
		t.Fatalf("source after edit = %q", m.Source)
	}
}

func TestIndexPageInjectsViewer(t *testing.T) {
	_, mux, _ := newPublishServer(t)
	cases := map[string]string{
		"ycchen":      `<meta name="wez-viewer" content="ycchen">`,
		"":            viewerMetaTag,
		`x"><script>`: viewerMetaTag,
	}
	for user, want := range cases {
		req := httptest.NewRequest("GET", "/", nil)
		if user != "" {
			req.Header.Set("X-Forwarded-User", user)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if !strings.Contains(rec.Body.String(), want) {
			t.Fatalf("user %q: body %s", user, rec.Body.String())
		}
	}
}

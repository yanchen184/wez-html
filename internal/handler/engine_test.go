package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeTokenFile(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestEnginesEmptyTokenFallsBackToVLLM(t *testing.T) {
	cfg := GenConfig{ClaudeBin: "/usr/bin/claude", ClaudeTokenFile: writeTokenFile(t, ""),
		VLLMURL: "http://v/v1", VLLMModel: "m"}
	if cfg.claudeReady() {
		t.Fatal("empty token file must not be ready")
	}
	if got := cfg.defaultEngine(); got != EngineVLLM {
		t.Fatalf("default = %s, want vllm", got)
	}
	if _, err := cfg.resolveEngine(EngineClaude); err == nil || !strings.Contains(err.Error(), "未設定") {
		t.Fatalf("claude should be rejected as 未設定, got %v", err)
	}
	if got, err := cfg.resolveEngine(""); err != nil || got != EngineVLLM {
		t.Fatalf("empty engine → %s, %v", got, err)
	}
}

func TestEnginesTokenPresentDefaultsToClaude(t *testing.T) {
	cfg := GenConfig{ClaudeBin: "/usr/bin/claude", ClaudeTokenFile: writeTokenFile(t, "tok\n"),
		VLLMURL: "http://v/v1", VLLMModel: "m"}
	if cfg.claudeToken() != "tok" {
		t.Fatalf("token not trimmed: %q", cfg.claudeToken())
	}
	if got := cfg.defaultEngine(); got != EngineClaude {
		t.Fatalf("default = %s, want claude", got)
	}
	if got, err := cfg.resolveEngine(EngineVLLM); err != nil || got != EngineVLLM {
		t.Fatalf("vllm should still be selectable: %s, %v", got, err)
	}
}

func TestResolveEngineUnknown(t *testing.T) {
	cfg := GenConfig{VLLMURL: "http://v/v1", VLLMModel: "m"}
	if _, err := cfg.resolveEngine("gpt"); err == nil {
		t.Fatal("unknown engine must error")
	}
}

func TestEnginesEndpoint(t *testing.T) {
	s := New(t.TempDir(), "http://x", nil, "")
	s.GenCfg = GenConfig{Enabled: true, ClaudeBin: "/nonexistent/claude",
		ClaudeTokenFile: writeTokenFile(t, ""), VLLMURL: "http://v/v1", VLLMModel: "m", DefaultUser: "ai"}
	mux := http.NewServeMux()
	s.Routes(mux)

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/engines", nil))
	if rec.Code != 200 {
		t.Fatalf("status %d", rec.Code)
	}
	var got struct {
		Engines []engineInfo `json:"engines"`
		Default string       `json:"default"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Default != EngineVLLM || len(got.Engines) != 2 || got.Engines[0].Ready || !got.Engines[1].Ready {
		t.Fatalf("unexpected engines payload: %+v", got)
	}
	if strings.Contains(rec.Body.String(), "tok") {
		t.Fatal("engines payload must not expose token")
	}
}

// 選 claude 但 token 未設定 → 400,不會建 job。
func TestGenerateRejectsUnconfiguredClaude(t *testing.T) {
	s := New(t.TempDir(), "http://x", nil, "")
	s.GenCfg = GenConfig{Enabled: true, ClaudeBin: "/nonexistent/claude",
		ClaudeTokenFile: writeTokenFile(t, ""), VLLMURL: "http://v/v1", VLLMModel: "m", DefaultUser: "ai"}
	mux := http.NewServeMux()
	s.Routes(mux)

	body, ct := multipartForm(map[string]string{"prompt": "做一頁", "site": "x1", "identity": "ai", "engine": "claude"})
	req := httptest.NewRequest(http.MethodPost, "/api/generate", body)
	req.Header.Set("Content-Type", ct)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("want 400, got %d (%s)", rec.Code, rec.Body.String())
	}
}

// vllm 引擎完整走一次:POST /api/generate → 假 vLLM 回 HTML → 輪詢 done → 站台落檔。
func TestGenerateViaVLLM(t *testing.T) {
	var gotModel string
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		var req chatReq
		_ = json.NewDecoder(r.Body).Decode(&req)
		gotModel = req.Model
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []map[string]any{{
			"message":       map[string]string{"role": "assistant", "content": "```html\n<!doctype html><html><body>hi</body></html>\n```"},
			"finish_reason": "stop",
		}}})
	}))
	defer fake.Close()

	root := t.TempDir()
	s := New(root, "http://x", nil, "")
	s.GenCfg = GenConfig{Enabled: true, VLLMURL: fake.URL + "/v1", VLLMModel: "gemma", DefaultUser: "ai"}
	mux := http.NewServeMux()
	s.Routes(mux)

	body, ct := multipartForm(map[string]string{"prompt": "做一頁", "site": "via-vllm", "identity": "ai"})
	req := httptest.NewRequest(http.MethodPost, "/api/generate", body)
	req.Header.Set("Content-Type", ct)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("want 202, got %d (%s)", rec.Code, rec.Body.String())
	}
	var acc struct{ Job string }
	_ = json.Unmarshal(rec.Body.Bytes(), &acc)

	var job genJob
	for i := 0; i < 100; i++ {
		r2 := httptest.NewRecorder()
		mux.ServeHTTP(r2, httptest.NewRequest(http.MethodGet, "/api/generate/"+acc.Job, nil))
		_ = json.Unmarshal(r2.Body.Bytes(), &job)
		if job.Status == "done" || job.Status == "error" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if job.Status != "done" || job.Engine != EngineVLLM {
		t.Fatalf("job = %+v", job)
	}
	if gotModel != "gemma" {
		t.Fatalf("model sent = %q", gotModel)
	}
	b, err := os.ReadFile(filepath.Join(root, "via-vllm", "index.html"))
	if err != nil || !strings.Contains(string(b), "<body>hi</body>") {
		t.Fatalf("site not written: %v %q", err, b)
	}
}

func TestExecVLLMTruncatedOutput(t *testing.T) {
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []map[string]any{{
			"message": map[string]string{"content": "<html>"}, "finish_reason": "length",
		}}})
	}))
	defer fake.Close()
	gs := newGenState(GenConfig{VLLMURL: fake.URL, VLLMModel: "m"})
	if _, msg := gs.execVLLM("x"); !strings.Contains(msg, "截斷") {
		t.Fatalf("want truncation error, got %q", msg)
	}
}

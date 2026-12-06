package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"time"
)

// engine.go — 生成用的模型引擎:claude(claude -p)與 vllm(OpenAI 相容 chat completions)。
// Claude 的 OAuth token 從 ClaudeTokenFile 讀,以 CLAUDE_CODE_OAUTH_TOKEN 傳給子程序;
// 檔案空白或不存在時 claude 標示未設定,預設改用 vllm。

const (
	EngineClaude = "claude"
	EngineVLLM   = "vllm"

	vllmMaxTokens = 8192
	// 本機 gemma4 31B 實測約 8~17 tokens/s,一頁 HTML 4000+ tokens,3 分鐘不夠。
	vllmTimeout = 10 * time.Minute
)

type engineInfo struct {
	Code  string `json:"code"`
	Label string `json:"label"`
	Ready bool   `json:"ready"`
}

// claudeToken 讀 token 檔;未指定檔案時回空字串。
func (c GenConfig) claudeToken() string {
	if c.ClaudeTokenFile == "" {
		return ""
	}
	b, err := os.ReadFile(c.ClaudeTokenFile)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// claudeReady:要有 claude 執行檔;有指定 token 檔時,檔案內容不可為空。
func (c GenConfig) claudeReady() bool {
	if c.ClaudeBin == "" {
		return false
	}
	if c.ClaudeTokenFile == "" {
		return true
	}
	return c.claudeToken() != ""
}

func (c GenConfig) vllmReady() bool { return c.VLLMURL != "" && c.VLLMModel != "" }

func (c GenConfig) engines() []engineInfo {
	return []engineInfo{
		{Code: EngineClaude, Label: "Claude", Ready: c.claudeReady()},
		{Code: EngineVLLM, Label: c.vllmLabel(), Ready: c.vllmReady()},
	}
}

func (c GenConfig) vllmLabel() string {
	if c.VLLMLabel != "" {
		return c.VLLMLabel
	}
	return "gemma4 31B"
}

// defaultEngine:claude 可用就用 claude,否則 vllm。
func (c GenConfig) defaultEngine() string {
	if c.claudeReady() {
		return EngineClaude
	}
	return EngineVLLM
}

// resolveEngine 把表單的 engine 值轉成可用引擎;空字串走預設。
func (c GenConfig) resolveEngine(req string) (string, error) {
	req = strings.TrimSpace(req)
	if req == "" {
		req = c.defaultEngine()
	}
	for _, e := range c.engines() {
		if e.Code != req {
			continue
		}
		if !e.Ready {
			return "", fmt.Errorf("engine %s 未設定", e.Label)
		}
		return e.Code, nil
	}
	return "", fmt.Errorf("unknown engine %q", req)
}

func (s *Server) enginesHandler(w http.ResponseWriter, r *http.Request, gs *genState) {
	if r.Method != http.MethodGet {
		writeErr(w, 405, "GET only")
		return
	}
	writeJSON(w, 200, map[string]any{
		"engines": gs.cfg.engines(),
		"default": gs.cfg.defaultEngine(),
	})
}

// execModel 依引擎跑一次生成;errMsg != "" 即失敗。
func (gs *genState) execModel(engine, prompt string) ([]byte, string) {
	if engine == EngineVLLM {
		return gs.execVLLM(prompt)
	}
	return gs.execClaude(prompt)
}

// execClaude 跑 claude -p 拿輸出;逾時 / 失敗回人話錯誤訊息(errMsg != "" 即失敗)。
func (gs *genState) execClaude(prompt string) (out []byte, errMsg string) {
	ctx, cancel := context.WithTimeout(context.Background(), genTimeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, gs.cfg.ClaudeBin, "-p", prompt,
		"--permission-mode", "bypassPermissions",
		"--allowedTools", "")
	// 清掉 CLAUDECODE 讓它走 stateless。
	env := append(os.Environ(), "CLAUDECODE=")
	if tok := gs.cfg.claudeToken(); tok != "" {
		env = append(env, "CLAUDE_CODE_OAUTH_TOKEN="+tok)
	}
	cmd.Env = env
	out, err := cmd.Output()
	if ctx.Err() == context.DeadlineExceeded {
		return nil, "generation timed out"
	}
	if err != nil {
		msg := fmt.Sprintf("claude failed: %v", err)
		var ee *exec.ExitError
		if errors.As(err, &ee) && len(ee.Stderr) > 0 {
			stderr := strings.TrimSpace(string(ee.Stderr))
			if len(stderr) > 500 {
				stderr = stderr[:500]
			}
			msg = fmt.Sprintf("claude failed: %v: %s", err, stderr)
		}
		return nil, msg
	}
	return out, ""
}

type chatReq struct {
	Model     string        `json:"model"`
	Messages  []chatMessage `json:"messages"`
	MaxTokens int           `json:"max_tokens"`
}

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type chatResp struct {
	Choices []struct {
		Message      chatMessage `json:"message"`
		FinishReason string      `json:"finish_reason"`
	} `json:"choices"`
}

// execVLLM 打 OpenAI 相容的 /chat/completions。
func (gs *genState) execVLLM(prompt string) ([]byte, string) {
	ctx, cancel := context.WithTimeout(context.Background(), vllmTimeout)
	defer cancel()

	body, _ := json.Marshal(chatReq{
		Model:     gs.cfg.VLLMModel,
		Messages:  []chatMessage{{Role: "user", Content: prompt}},
		MaxTokens: vllmMaxTokens,
	})
	url := strings.TrimRight(gs.cfg.VLLMURL, "/") + "/chat/completions"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Sprintf("vllm request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := http.DefaultClient.Do(req)
	if ctx.Err() == context.DeadlineExceeded {
		return nil, "generation timed out"
	}
	if err != nil {
		return nil, fmt.Sprintf("連不到 %s:%v", gs.cfg.vllmLabel(), err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, fmt.Sprintf("vllm read: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		msg := strings.TrimSpace(string(raw))
		if len(msg) > 300 {
			msg = msg[:300]
		}
		return nil, fmt.Sprintf("%s 回 HTTP %d: %s", gs.cfg.vllmLabel(), resp.StatusCode, msg)
	}
	var cr chatResp
	if err := json.Unmarshal(raw, &cr); err != nil || len(cr.Choices) == 0 {
		return nil, fmt.Sprintf("%s 回應格式不對", gs.cfg.vllmLabel())
	}
	if cr.Choices[0].FinishReason == "length" {
		return nil, fmt.Sprintf("%s 輸出超過 %d tokens 被截斷,請把需求拆小", gs.cfg.vllmLabel(), vllmMaxTokens)
	}
	return []byte(cr.Choices[0].Message.Content), ""
}

package main

import (
	"context"
	"flag"
	"log"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"time"

	"github.com/yanchen184/wez-html/internal/handler"
	"github.com/yanchen184/wez-html/internal/web"
)

func main() {
	listen := flag.String("listen", "0.0.0.0:8090", "listen address")
	root := flag.String("root", "/var/lib/wez-html", "site root dir")
	publicURL := flag.String("public-url", "http://localhost:8090", "public URL (for upload response)")
	reapInterval := flag.Duration("reap-interval", 6*time.Hour, "expired site sweep interval")
	enableGenerate := flag.Bool("enable-generate", false, "enable AI website generation endpoint (/new, /api/generate)")
	claudeBin := flag.String("claude-bin", "", "path to claude CLI (default: look up 'claude' in PATH)")
	claudeTokenFile := flag.String("claude-token-file", "", "file holding CLAUDE_CODE_OAUTH_TOKEN; empty file = claude engine not configured")
	vllmURL := flag.String("vllm-url", "", "OpenAI-compatible base URL for the vllm engine, e.g. http://10.1.1.7:8000/v1")
	vllmModel := flag.String("vllm-model", "", "model name for the vllm engine")
	vllmLabel := flag.String("vllm-label", "gemma4 31B", "display name of the vllm engine")
	genUser := flag.String("gen-user", "ai", "default uploader identity for generated sites")
	publishSecret := flag.String("publish-secret", "", "shared secret for POST /api/publish; empty = read $WEZHTML_PUBLISH_SECRET; both empty = endpoint disabled")
	flag.Parse()

	if err := os.MkdirAll(*root, 0o755); err != nil {
		log.Fatalf("mkdir root: %v", err)
	}

	indexHTML, err := web.FS.ReadFile("index.html")
	if err != nil {
		log.Fatalf("embed index html: %v", err)
	}
	faviconBytes, err := web.FS.ReadFile("favicon.svg")
	if err != nil {
		log.Fatalf("embed favicon: %v", err)
	}

	srv := handler.New(*root, *publicURL, indexHTML, string(faviconBytes))
	if *publishSecret == "" {
		*publishSecret = os.Getenv("WEZHTML_PUBLISH_SECRET")
	}
	srv.PublishSecret = *publishSecret
	if *publishSecret != "" {
		log.Println("publish endpoint enabled: /api/publish")
	}
	if *enableGenerate {
		bin := *claudeBin
		if bin == "" {
			if p, err := exec.LookPath("claude"); err == nil {
				bin = p
			}
		}
		cfg := handler.GenConfig{
			Enabled:         true,
			ClaudeBin:       bin,
			ClaudeTokenFile: *claudeTokenFile,
			VLLMURL:         *vllmURL,
			VLLMModel:       *vllmModel,
			VLLMLabel:       *vllmLabel,
			DefaultUser:     *genUser,
		}
		if bin == "" && (*vllmURL == "" || *vllmModel == "") {
			log.Println("warning: --enable-generate set but neither claude nor --vllm-url/--vllm-model is available; generate endpoint disabled")
		} else {
			srv.GenCfg = cfg
			log.Printf("AI generate endpoint enabled: /new  (claude=%q, vllm=%q model=%q, default-user=%s)", bin, *vllmURL, *vllmModel, *genUser)
		}
	}
	mux := http.NewServeMux()
	srv.Routes(mux)

	// 自動下架已停用:站台上傳後常駐,不再因 TTL 被自動清掉。
	// --reap-interval flag 仍接收以維持既有 service / 呼叫相容,但不再啟動 sweep。
	_ = reapInterval

	httpSrv := &http.Server{
		Addr:              *listen,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       10 * time.Minute, // 大檔上傳
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}

	go func() {
		log.Printf("wez-html listening on %s, root=%s", *listen, *root)
		if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("listen: %v", err)
		}
	}()

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	<-sig
	log.Println("shutdown")
	shutdownCtx, cancel2 := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel2()
	_ = httpSrv.Shutdown(shutdownCtx)
}

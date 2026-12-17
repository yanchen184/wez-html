package handler

import (
	"crypto/hmac"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/yanchen184/wez-html/internal/archive"
	"github.com/yanchen184/wez-html/internal/meta"
)

// 服務對服務的發佈端點(openui 用)。呼叫端帶 X-Publish-Secret,比對相符才採用 body 裡的 identity。
// PublishSecret 為空時不掛這兩條路由。
//
//	POST /api/publish                       {site, identity, project_name, html}
//	GET  /api/publish/check?site=&identity= → {status: free|mine|taken, owner}
func (s *Server) registerPublish(mux *http.ServeMux) {
	if s.PublishSecret == "" {
		return
	}
	mux.HandleFunc("/api/publish", s.publish)
	mux.HandleFunc("/api/publish/check", s.publishCheck)
}

func (s *Server) publishAuthorized(r *http.Request) bool {
	given := r.Header.Get("X-Publish-Secret")
	return given != "" && hmac.Equal([]byte(given), []byte(s.PublishSecret))
}

// siteOwner 回傳站台目前的 uploader;站台不存在回 ""。
func (s *Server) siteOwner(site string) (string, error) {
	m, err := meta.Load(s.Root, site)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if _, statErr := os.Stat(filepath.Join(s.Root, site)); statErr == nil {
				return "", fmt.Errorf("site %s exists without meta", site)
			}
			return "", nil
		}
		return "", err
	}
	return m.Uploader, nil
}

func (s *Server) publishCheck(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, 405, "GET only")
		return
	}
	if !s.publishAuthorized(r) {
		writeErr(w, 401, "bad publish secret")
		return
	}
	site := strings.TrimSpace(r.URL.Query().Get("site"))
	identity := strings.TrimSpace(r.URL.Query().Get("identity"))
	if !siteRe.MatchString(site) {
		writeErr(w, 400, "site must match ^[a-z0-9-]{1,40}$")
		return
	}
	if !identityRe.MatchString(identity) {
		writeErr(w, 400, "identity must match ^[a-zA-Z0-9_-]{1,20}$")
		return
	}
	owner, err := s.siteOwner(site)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	status := "free"
	switch {
	case owner == "":
	case owner == identity:
		status = "mine"
	default:
		status = "taken"
	}
	writeJSON(w, 200, map[string]any{"status": status, "site": site, "owner": owner})
}

func (s *Server) publish(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, 405, "POST only")
		return
	}
	if !s.publishAuthorized(r) {
		writeErr(w, 401, "bad publish secret")
		return
	}
	var body struct {
		Site        string `json:"site"`
		Identity    string `json:"identity"`
		ProjectName string `json:"project_name"`
		HTML        string `json:"html"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, int64(archive.MaxFileSize+1024*1024))).Decode(&body); err != nil {
		writeErr(w, 400, "bad json")
		return
	}
	site := strings.TrimSpace(body.Site)
	identity := strings.TrimSpace(body.Identity)
	if !siteRe.MatchString(site) {
		writeErr(w, 400, "site must match ^[a-z0-9-]{1,40}$")
		return
	}
	if !identityRe.MatchString(identity) {
		writeErr(w, 400, "identity must match ^[a-zA-Z0-9_-]{1,20}$")
		return
	}
	projectName, err := normalizeProjectName(body.ProjectName)
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	if strings.TrimSpace(body.HTML) == "" {
		writeErr(w, 400, "html required")
		return
	}
	if int64(len(body.HTML)) > archive.MaxFileSize {
		writeErr(w, 413, fmt.Sprintf("html too big (max %dMB)", archive.MaxFileSize/1024/1024))
		return
	}

	// 檢查擁有者與寫檔要一起做,避免兩個發佈同時搶同一個站名。
	s.publishMu.Lock()
	defer s.publishMu.Unlock()
	owner, err := s.siteOwner(site)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if owner != "" && owner != identity {
		writeJSON(w, http.StatusForbidden, map[string]any{
			"status": "taken",
			"site":   site,
			"owner":  owner,
			"error":  fmt.Sprintf("site %s belongs to %s", site, owner),
		})
		return
	}
	n, err := s.writeSiteHTML(site, identity, projectName, "openui", "", meta.SourceOpenUI, []byte(body.HTML), DefaultTTL)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	updated := owner != ""
	log.Printf("publish: site=%s uploader=%s size=%d updated=%t", site, identity, n, updated)
	writeJSON(w, 200, map[string]any{
		"status":     "ok",
		"site":       site,
		"url":        fmt.Sprintf("%s/%s/", s.PublicURL, site),
		"uploader":   identity,
		"updated":    updated,
		"size_bytes": n,
	})
}

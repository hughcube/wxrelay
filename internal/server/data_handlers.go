package server

import (
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/hughcube/wxrelay/internal/ilink"
	"github.com/hughcube/wxrelay/internal/relay"
)

func (s *Server) registerDataRoutes() {
	// 1. Standard iLink transparent proxy endpoints (/ilink/bot/*) -> CHAT_KEY auth only
	s.dataMux.HandleFunc("/ilink/bot/", s.handleILinkProxy)

	// 2. Dynamic high-entropy custom push endpoints (/<PUSH_PATH_PREFIX>/*) -> PUSH_KEY auth only
	s.dataMux.HandleFunc("/", s.handleDynamicPushDispatch)
}

func (s *Server) handleILinkProxy(w http.ResponseWriter, r *http.Request) {
	// Reject non-CHAT_KEY credentials (including PUSH_KEY and raw WeChat bot_token)
	tok := extractBearer(r)
	if !s.hub.Store().ValidateChatKey(tok) {
		writeJSON(w, http.StatusUnauthorized, map[string]any{
			"ret":    -401,
			"errmsg": "invalid chat_key",
		})
		return
	}

	sub := strings.Trim(strings.TrimPrefix(r.URL.Path, "/ilink/bot/"), "/")
	switch sub {
	case "getupdates":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		// Read & discard body (upstream cursor is centrally managed by UpstreamPoller)
		_, _ = io.ReadAll(io.LimitReader(r.Body, 1<<20))
		raw, err := s.hub.WaitForChatUpdates(r.Context(), clientIP(r), 30*time.Second)
		if err != nil {
			switch {
			case errors.Is(err, relay.ErrPollerReplaced):
				writeJSON(w, http.StatusConflict, map[string]any{"ret": -409, "errmsg": err.Error()})
			case errors.Is(err, relay.ErrSessionExpired):
				writeJSON(w, http.StatusOK, map[string]any{"ret": ilink.RetSessionExpired, "errcode": ilink.RetSessionExpired, "errmsg": err.Error()})
			case errors.Is(err, relay.ErrNotLoggedIn):
				writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ret": -503, "errmsg": err.Error()})
			default:
				writeJSON(w, http.StatusBadGateway, map[string]any{"ret": -502, "errmsg": err.Error()})
			}
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(raw)

	case "sendmessage":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		rawBody, err := io.ReadAll(io.LimitReader(r.Body, 8<<20))
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ret": -400, "errmsg": "read body failed"})
			return
		}
		status, ct, respBody, err := s.hub.ProxySendMessageRaw(r.Context(), rawBody)
		if err != nil {
			if errors.Is(err, relay.ErrSendQueueFull) {
				writeJSON(w, http.StatusTooManyRequests, map[string]any{"ret": -429, "errmsg": err.Error()})
				return
			}
			writeJSON(w, http.StatusBadGateway, map[string]any{"ret": -502, "errmsg": err.Error()})
			return
		}
		if ct == "" {
			ct = "application/json; charset=utf-8"
		}
		w.Header().Set("Content-Type", ct)
		w.WriteHeader(status)
		_, _ = w.Write(respBody)

	case "msg/notifystart", "msg/notifystop":
		// Protect shared upstream liveness: never let a single chat harness shutdown kill the proxy's receive state
		writeJSON(w, http.StatusOK, map[string]any{"ret": 0})

	default:
		// 100% transparent raw pass-through for getuploadurl, getconfig, sendtyping, and any future Tencent endpoints
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		rawBody, err := io.ReadAll(io.LimitReader(r.Body, 8<<20))
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ret": -400, "errmsg": "read body failed"})
			return
		}
		status, ct, respBody, err := s.hub.ProxyRawPost(r.Context(), r.URL.Path, rawBody)
		if err != nil {
			log.Printf("[ilink] passthrough path=%s err=%v", r.URL.Path, err)
			writeJSON(w, http.StatusBadGateway, map[string]any{"ret": -502, "errmsg": err.Error()})
			return
		}
		log.Printf("[ilink] passthrough path=%s status=%d", r.URL.Path, status)
		if ct == "" {
			ct = "application/json; charset=utf-8"
		}
		w.Header().Set("Content-Type", ct)
		w.WriteHeader(status)
		_, _ = w.Write(respBody)
	}
}

func (s *Server) handleDynamicPushDispatch(w http.ResponseWriter, r *http.Request) {
	prefix := "/" + s.hub.Store().PushPathPrefix() + "/"
	if !strings.HasPrefix(r.URL.Path, prefix) {
		http.NotFound(w, r)
		return
	}

	tok := extractBearer(r)
	_, keyName, ok := s.hub.Store().ValidatePushKey(tok)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]any{
			"ok":    false,
			"code":  "UNAUTHORIZED",
			"error": "invalid push_key",
		})
		return
	}

	action := strings.TrimPrefix(r.URL.Path, prefix)
	switch action {
	case "status":
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		st := s.hub.Status()
		okStatus := st.LoggedIn && !st.SessionExpired
		resp := map[string]any{
			"ok":                       okStatus,
			"ready_to_push":            okStatus && st.HasContextToken,
			"logged_in":                st.LoggedIn,
			"session_expired":          st.SessionExpired,
			"has_context_token":        st.HasContextToken,
			"context_token_age_sec":    st.ContextTokenAgeSec,
			"context_token_updated_at": st.ContextTokenUpdated,
			"chat_harness_online":      st.ChatHarnessOnline,
			"pending_replay_count":     st.PendingReplayCount,
			"heartbeat_ok":             st.HeartbeatOK,
			"last_heartbeat_at":        st.LastHeartbeatAt,
		}
		if !st.LoggedIn {
			resp["code"] = "NOT_LOGGED_IN"
			resp["message"] = relay.ErrNotLoggedIn.Error()
		} else if st.SessionExpired {
			resp["code"] = "SESSION_EXPIRED"
			resp["message"] = relay.ErrSessionExpired.Error()
		}
		writeJSON(w, http.StatusOK, resp)

	case "text":
		s.handlePushText(w, r, keyName)

	case "file":
		s.handlePushFile(w, r, keyName)

	case "media/presign":
		s.handlePushMediaPresign(w, r)

	case "media/send":
		s.handlePushMediaSend(w, r, keyName)

	default:
		http.NotFound(w, r)
	}
}

func (s *Server) handlePushText(w http.ResponseWriter, r *http.Request, keyName string) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Text     string `json:"text"`
		ToUserID string `json:"to_user_id"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "code": "BAD_JSON", "error": err.Error()})
		return
	}
	if strings.TrimSpace(req.Text) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "code": "EMPTY_TEXT", "error": "text is required"})
		return
	}

	items := []ilink.MessageItem{{
		Type:     ilink.ItemTypeText,
		TextItem: &ilink.TextItem{Text: req.Text},
	}}
	out := s.hub.PushItems(r.Context(), keyName, "文本消息", req.ToUserID, items)
	log.Printf("[push] source=%s type=text ok=%v code=%s ret=%d queued=%v", keyName, out.OK, out.Code, out.WeixinRet, out.QueuedReplay)
	status := http.StatusOK
	if !out.OK {
		status = pushErrorHTTPStatus(out.Code)
	}
	writeJSON(w, status, out)
}

func (s *Server) handlePushFile(w http.ResponseWriter, r *http.Request, keyName string) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	// Bound concurrent large multipart uploads to prevent OOM on 256MB containers
	select {
	case s.uploadSem <- struct{}{}:
		defer func() { <-s.uploadSem }()
	default:
		writeJSON(w, http.StatusTooManyRequests, map[string]any{
			"ok":    false,
			"code":  "QUEUE_FULL",
			"error": "too many concurrent file uploads, please retry shortly or use direct CDN mode",
		})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, s.cfg.MaxUploadBytes+1<<20)
	if err := r.ParseMultipartForm(16 << 20); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "code": "BAD_MULTIPART", "error": err.Error()})
		return
	}
	defer func() {
		if r.MultipartForm != nil {
			_ = r.MultipartForm.RemoveAll()
		}
	}()

	file, header, err := r.FormFile("file")
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "code": "MISSING_FILE", "error": "form field 'file' is required"})
		return
	}
	defer file.Close()

	data, err := io.ReadAll(io.LimitReader(file, s.cfg.MaxUploadBytes+1))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "code": "READ_FILE_FAILED", "error": err.Error()})
		return
	}
	if len(data) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "code": "EMPTY_FILE", "error": "cannot push empty 0-byte file"})
		return
	}
	if int64(len(data)) > s.cfg.MaxUploadBytes {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]any{"ok": false, "code": "FILE_TOO_LARGE", "error": "file exceeds max upload limit"})
		return
	}

	filename := strings.TrimSpace(r.FormValue("filename"))
	if filename == "" && header != nil {
		filename = header.Filename
	}
	filename = sanitizeFilename(filename)
	asType := r.FormValue("as_type")
	caption := r.FormValue("caption")
	toUserID := r.FormValue("to_user_id")

	out := s.hub.UploadAndPushFile(r.Context(), keyName, toUserID, filename, asType, caption, data)
	log.Printf("[push] source=%s type=file name=%q size=%d ok=%v code=%s ret=%d queued=%v", keyName, filename, len(data), out.OK, out.Code, out.WeixinRet, out.QueuedReplay)
	status := http.StatusOK
	if !out.OK {
		status = pushErrorHTTPStatus(out.Code)
	}
	writeJSON(w, status, out)
}

func (s *Server) handlePushMediaPresign(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req ilink.GetUploadURLRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 256<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "code": "BAD_JSON", "error": err.Error()})
		return
	}
	if req.MediaType != ilink.UploadMediaImage && req.MediaType != ilink.UploadMediaFile {
		req.MediaType = ilink.UploadMediaFile
	}
	req.NoNeedThumb = true

	resp, uploadURL, err := s.hub.PresignUpload(r.Context(), req)
	if err != nil {
		code := "PRESIGN_FAILED"
		status := http.StatusBadGateway
		if errors.Is(err, relay.ErrNotLoggedIn) {
			code = "NOT_LOGGED_IN"
			status = http.StatusServiceUnavailable
		} else if errors.Is(err, relay.ErrSessionExpired) {
			code = "SESSION_EXPIRED"
			status = http.StatusServiceUnavailable
		} else if errors.Is(err, relay.ErrNoContextToken) {
			code = "NO_CONTEXT_TOKEN"
			status = http.StatusConflict
		} else if errors.Is(err, relay.ErrContextExpired) {
			code = "CONTEXT_TOKEN_EXPIRED"
			status = http.StatusConflict
		}
		writeJSON(w, status, map[string]any{"ok": false, "code": code, "error": err.Error()})
		return
	}
	if strings.TrimSpace(uploadURL) == "" {
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "code": "PRESIGN_INVALID", "error": "upstream returned empty upload_url"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":              true,
		"upload_url":      uploadURL,
		"upload_param":    resp.UploadParam,
		"upload_full_url": resp.UploadFullURL,
	})
}

func (s *Server) handlePushMediaSend(w http.ResponseWriter, r *http.Request, keyName string) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		ToUserID string              `json:"to_user_id"`
		Summary  string              `json:"summary"`
		Caption  string              `json:"caption"`
		Items    []ilink.MessageItem `json:"items"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 512<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "code": "BAD_JSON", "error": err.Error()})
		return
	}
	if len(req.Items) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "code": "EMPTY_ITEMS", "error": "items is required"})
		return
	}
	for i := range req.Items {
		it := &req.Items[i]
		switch it.Type {
		case ilink.ItemTypeText:
			if it.TextItem == nil || strings.TrimSpace(it.TextItem.Text) == "" {
				writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "code": "INVALID_ITEM", "error": "text_item.text is required"})
				return
			}
		case ilink.ItemTypeImage:
			if it.ImageItem == nil || it.ImageItem.Media == nil || strings.TrimSpace(it.ImageItem.Media.EncryptQueryParam) == "" {
				writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "code": "INVALID_ITEM", "error": "image_item.media.encrypt_query_param is required"})
				return
			}
		case ilink.ItemTypeFile:
			if it.FileItem == nil || it.FileItem.Media == nil || strings.TrimSpace(it.FileItem.Media.EncryptQueryParam) == "" {
				writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "code": "INVALID_ITEM", "error": "file_item.media.encrypt_query_param is required"})
				return
			}
			it.FileItem.FileName = sanitizeFilename(it.FileItem.FileName)
		default:
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "code": "INVALID_ITEM", "error": "unsupported item type"})
			return
		}
	}
	summary := req.Summary
	if summary == "" {
		summary = "直传文件/图片"
	}
	out := s.hub.PushItemsWithCaption(r.Context(), keyName, summary, req.ToUserID, req.Items, req.Caption)
	log.Printf("[push] source=%s type=media_direct ok=%v code=%s ret=%d queued=%v", keyName, out.OK, out.Code, out.WeixinRet, out.QueuedReplay)
	status := http.StatusOK
	if !out.OK {
		status = pushErrorHTTPStatus(out.Code)
	}
	writeJSON(w, status, out)
}

func sanitizeFilename(name string) string {
	// Normalize Windows backslashes so Linux filepath.Base strips directories cleanly
	name = strings.ReplaceAll(name, "\\", "/")
	name = filepath.Base(strings.TrimSpace(name))
	var b strings.Builder
	for _, r := range name {
		if r >= 0x20 && r != 0x7f {
			b.WriteRune(r)
		}
	}
	cleaned := strings.TrimSpace(b.String())
	if cleaned == "" || cleaned == "." || cleaned == ".." {
		return "attachment.bin"
	}
	return cleaned
}

func pushErrorHTTPStatus(code string) int {
	switch code {
	case "NOT_LOGGED_IN", "SESSION_EXPIRED":
		return http.StatusServiceUnavailable
	case "NO_CONTEXT_TOKEN", "CONTEXT_TOKEN_EXPIRED":
		return http.StatusConflict
	case "QUEUE_FULL":
		return http.StatusTooManyRequests
	default:
		return http.StatusBadGateway
	}
}

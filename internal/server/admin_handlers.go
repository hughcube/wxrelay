package server

import (
	_ "embed"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"strings"

	"github.com/hughcube/wxrelay/internal/ilink"
)

//go:embed admin_ui.html
var adminUIHTML []byte

func (s *Server) registerAdminRoutes() {
	s.adminMux.HandleFunc("/", s.handleAdminUI)
	s.adminMux.HandleFunc("/admin", s.handleAdminUI)
	s.adminMux.HandleFunc("/admin/", s.handleAdminUI)

	s.adminMux.HandleFunc("/api/overview", s.handleAdminOverview)
	s.adminMux.HandleFunc("/api/login/start", s.handleAdminLoginStart)
	s.adminMux.HandleFunc("/api/login/status", s.handleAdminLoginStatus)
	s.adminMux.HandleFunc("/api/logout", s.handleAdminLogout)
	s.adminMux.HandleFunc("/api/chat-key/rotate", s.handleAdminRotateChatKey)
	s.adminMux.HandleFunc("/api/push-keys", s.handleAdminPushKeys)
	s.adminMux.HandleFunc("/api/push-keys/", s.handleAdminPushKeyItem)
	s.adminMux.HandleFunc("/api/settings/pending-replay", s.handleAdminPendingReplay)
	s.adminMux.HandleFunc("/api/settings/control-command", s.handleAdminControlCommand)
	s.adminMux.HandleFunc("/api/test/text", s.handleAdminTestText)
	s.adminMux.HandleFunc("/api/test/dingtalk", s.handleAdminTestDingTalk)
}

func adminActor(r *http.Request) string {
	if dn := strings.TrimSpace(r.Header.Get("X-SSL-Client-DN")); dn != "" {
		return dn
	}
	return clientIP(r)
}

func (s *Server) handleAdminUI(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" && r.URL.Path != "/admin" && r.URL.Path != "/admin/" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(adminUIHTML)
}

func (s *Server) handleAdminOverview(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	chatPrefix, chatRotatedAt := s.hub.Store().ChatKeyMeta()
	apiOrigin := ""
	if s.cfg.APIHost != "" {
		apiOrigin = "https://" + s.cfg.APIHost
	}
	pushPrefix := s.hub.Store().PushPathPrefix()
	pushEndpoint := "/" + pushPrefix
	if apiOrigin != "" {
		pushEndpoint = apiOrigin + "/" + pushPrefix
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":          s.hub.Status(),
		"api_origin":      apiOrigin,
		"push_prefix":     pushPrefix,
		"push_endpoint":   pushEndpoint,
		"chat_key_meta":   map[string]any{"prefix": chatPrefix, "secret": s.hub.Store().ChatKeySecret(), "rotated_at": chatRotatedAt},
		"push_keys":       s.hub.Store().ListPushKeys(),
		"control_command": s.hub.ControlCommandConfig(),
		"mtls_dn":         strings.TrimSpace(r.Header.Get("X-SSL-Client-DN")),
		"mtls_verified":   strings.TrimSpace(r.Header.Get("X-SSL-Client-Verify")) == "SUCCESS",
		"qr_session":      s.hub.GetQRLoginSession(),
	})
}

func (s *Server) handleAdminLoginStart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	log.Printf("[admin] actor=%q started QR login", adminActor(r))
	sess, err := s.hub.StartQRLogin()
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "session": sess})
}

func (s *Server) handleAdminLoginStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"session": s.hub.GetQRLoginSession(),
		"status":  s.hub.Status(),
	})
}

func (s *Server) handleAdminLogout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	log.Printf("[admin] actor=%q logged out WeChat credentials", adminActor(r))
	if err := s.hub.Logout(); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleAdminRotateChatKey(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	log.Printf("[admin] actor=%q rotated CHAT_KEY", adminActor(r))
	key, err := s.hub.Store().RotateChatKey()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "chat_key": key})
}

func (s *Server) handleAdminPushKeys(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "push_keys": s.hub.Store().ListPushKeys()})
	case http.MethodPost:
		var req struct {
			Name string `json:"name"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		view, secret, err := s.hub.Store().CreatePushKey(req.Name)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		log.Printf("[admin] actor=%q created push_key id=%s name=%q", adminActor(r), view.ID, view.Name)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "key": view, "secret": secret})
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleAdminPushKeyItem(w http.ResponseWriter, r *http.Request) {
	id := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/push-keys/"), "/")
	if id == "" {
		http.NotFound(w, r)
		return
	}
	switch r.Method {
	case http.MethodPatch:
		var req struct {
			Enabled bool `json:"enabled"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 4<<10)).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		if err := s.hub.Store().SetPushKeyEnabled(id, req.Enabled); err != nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		log.Printf("[admin] actor=%q set push_key id=%s enabled=%v", adminActor(r), id, req.Enabled)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	case http.MethodDelete:
		if err := s.hub.Store().DeletePushKey(id); err != nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		log.Printf("[admin] actor=%q deleted push_key id=%s", adminActor(r), id)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleAdminPendingReplay(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Enabled bool `json:"enabled"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	if err := s.hub.Store().SetPendingReplayEnabled(req.Enabled); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "enabled": req.Enabled})
}

func (s *Server) handleAdminControlCommand(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Enabled bool   `json:"enabled"`
		Prefix  string `json:"prefix"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	if strings.TrimSpace(req.Prefix) == "" {
		req.Prefix = s.hub.ControlCommandConfig().Prefix
	}
	cfg, err := s.hub.SetControlCommandConfig(req.Enabled, req.Prefix)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	log.Printf("[admin] actor=%q updated control_command enabled=%v prefix=%q", adminActor(r), cfg.Enabled, cfg.Prefix)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "control_command": cfg})
}

func (s *Server) handleAdminTestText(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Text string `json:"text"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 32<<10)).Decode(&req)
	if strings.TrimSpace(req.Text) == "" {
		req.Text = "WxRelay 联调测试消息：微信推送通道正常。"
	}
	out := s.hub.PushItems(r.Context(), "admin-ui", "后台测试", "", []ilink.MessageItem{
		{Type: ilink.ItemTypeText, TextItem: &ilink.TextItem{Text: req.Text}},
	})
	status := http.StatusOK
	if !out.OK {
		status = pushErrorHTTPStatus(out.Code)
	}
	writeJSON(w, status, out)
}

func (s *Server) handleAdminTestDingTalk(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !s.hub.DingTalk().Enabled() {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "DING_TALK_ROBOT_URL not configured or disabled"})
		return
	}
	sent, err := s.hub.DingTalk().SendMarkdown(r.Context(), "", 0, "WxRelay 钉钉通知测试", "### ✅ WxRelay 钉钉告警通道测试成功\n\n当微信登录态过期（-14）、通道休眠暂存（-2）或主聊天双开冲突时，将通过此群通知你。")
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": sent})
}

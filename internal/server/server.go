package server

import (
	"crypto/subtle"
	"encoding/json"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strings"

	"github.com/hughcube/wxrelay/internal/config"
	"github.com/hughcube/wxrelay/internal/relay"
)

type Server struct {
	cfg       config.Config
	hub       *relay.Hub
	dataMux   *http.ServeMux
	adminMux  *http.ServeMux
	uploadSem chan struct{}
}

func New(cfg config.Config, hub *relay.Hub) *Server {
	s := &Server{
		cfg:       cfg,
		hub:       hub,
		dataMux:   http.NewServeMux(),
		adminMux:  http.NewServeMux(),
		uploadSem: make(chan struct{}, 2),
	}
	s.registerDataRoutes()
	s.registerAdminRoutes()
	return s
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	host := extractHost(r.Host)

	// Allow loopback healthcheck for local / orchestrator probing regardless of Host
	if r.URL.Path == "/devops/healthcheck" && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
		if host == s.cfg.APIHost || s.cfg.APIHost == "" || isLoopback(r.RemoteAddr) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			if r.Method == http.MethodGet {
				_, _ = w.Write([]byte(`{"ok":true}`))
			}
			return
		}
	}

	// Strict Host-based routing (single-port zero-bypass isolation)
	if s.cfg.AdminHost != "" && host == s.cfg.AdminHost {
		s.serveAdmin(w, r)
		return
	}
	if s.cfg.APIHost != "" && host == s.cfg.APIHost {
		s.dataMux.ServeHTTP(w, r)
		return
	}

	// Local dev convenience only when API_HOST / ADMIN_HOST are unset
	if s.cfg.APIHost == "" && s.cfg.AdminHost == "" {
		if r.URL.Path == "/admin" || strings.HasPrefix(r.URL.Path, "/admin/") || strings.HasPrefix(r.URL.Path, "/api/") {
			s.serveAdmin(w, r)
			return
		}
		s.dataMux.ServeHTTP(w, r)
		return
	}

	// Unknown Host -> silent 404 (never falls through to Admin!)
	http.NotFound(w, r)
}

func (s *Server) serveAdmin(w http.ResponseWriter, r *http.Request) {
	if s.cfg.AdminRequireMTLS {
		// Depth-in-defense: public vhosts strip X-SSL-Client-Verify while mTLS vhosts
		// inject SUCCESS only after CA + CRL + RBAC verification passes.
		verify := strings.TrimSpace(r.Header.Get("X-SSL-Client-Verify"))
		if verify != "SUCCESS" {
			writeJSON(w, http.StatusForbidden, map[string]any{
				"ok":    false,
				"code":  "MTLS_REQUIRED",
				"error": "valid mTLS client certificate is required",
			})
			return
		}
	} else if s.cfg.AdminDevToken != "" {
		tok := extractBearer(r)
		if tok == "" {
			tok = r.URL.Query().Get("token")
		}
		if subtle.ConstantTimeCompare([]byte(tok), []byte(s.cfg.AdminDevToken)) != 1 {
			writeJSON(w, http.StatusUnauthorized, map[string]any{
				"ok":    false,
				"code":  "UNAUTHORIZED",
				"error": "invalid admin dev token",
			})
			return
		}
	}

	if isMutatingMethod(r.Method) {
		if errMsg := validateAdminMutationCSRF(r); errMsg != "" {
			writeJSON(w, http.StatusForbidden, map[string]any{
				"ok":    false,
				"code":  "CSRF_REJECTED",
				"error": errMsg,
			})
			return
		}
	}

	s.adminMux.ServeHTTP(w, r)
}

func isMutatingMethod(method string) bool {
	switch method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return true
	default:
		return false
	}
}

// validateAdminMutationCSRF blocks cross-site browser CSRF (even when mTLS client cert is auto-attached):
// 1. Rejects non-same-origin Sec-Fetch-Site / Origin headers.
// 2. Requires Content-Type: application/json (cannot be sent by CORS simple requests without preflight).
func validateAdminMutationCSRF(r *http.Request) string {
	if sfs := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site"))); sfs != "" {
		if sfs != "same-origin" && sfs != "none" {
			return "cross-site admin request blocked (Sec-Fetch-Site)"
		}
	}
	if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" {
		u, err := url.Parse(origin)
		if err != nil || u.Host == "" || !strings.EqualFold(u.Host, strings.TrimSpace(r.Host)) {
			return "cross-site admin request blocked (Origin mismatch)"
		}
	}
	ct := strings.TrimSpace(r.Header.Get("Content-Type"))
	mediaType, _, err := mime.ParseMediaType(ct)
	if err != nil || !strings.EqualFold(mediaType, "application/json") {
		return "admin mutating requests must use Content-Type: application/json"
	}
	return ""
}

func extractHost(raw string) string {
	raw = strings.ToLower(strings.TrimSpace(raw))
	if h, _, err := net.SplitHostPort(raw); err == nil {
		return h
	}
	if idx := strings.IndexByte(raw, ':'); idx >= 0 {
		return raw[:idx]
	}
	return raw
}

func isLoopback(remoteAddr string) bool {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func extractBearer(r *http.Request) string {
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(auth) > 7 && strings.EqualFold(auth[:7], "Bearer ") {
		return strings.TrimSpace(auth[7:])
	}
	if k := strings.TrimSpace(r.Header.Get("X-API-Key")); k != "" {
		return k
	}
	return ""
}

func clientIP(r *http.Request) string {
	if xri := strings.TrimSpace(r.Header.Get("X-Real-IP")); xri != "" {
		return xri
	}
	if xff := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); xff != "" {
		parts := strings.Split(xff, ",")
		return strings.TrimSpace(parts[0])
	}
	return r.RemoteAddr
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

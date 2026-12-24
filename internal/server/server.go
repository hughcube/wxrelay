package server

import (
	"crypto/subtle"
	"encoding/json"
	"net"
	"net/http"
	"strings"

	"github.com/hughcube/wxrelay/internal/config"
	"github.com/hughcube/wxrelay/internal/relay"
)

type Server struct {
	cfg      config.Config
	hub      *relay.Hub
	dataMux  *http.ServeMux
	adminMux *http.ServeMux
}

func New(cfg config.Config, hub *relay.Hub) *Server {
	s := &Server{
		cfg:      cfg,
		hub:      hub,
		dataMux:  http.NewServeMux(),
		adminMux: http.NewServeMux(),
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
		if strings.HasPrefix(r.URL.Path, "/admin") {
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

	s.adminMux.ServeHTTP(w, r)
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

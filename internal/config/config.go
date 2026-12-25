package config

import (
	"os"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	ListenAddr            string
	APIHost               string
	AdminHost             string
	DataDir               string
	MasterKey             string
	AdminRequireMTLS      bool
	AdminDevToken         string
	ILinkBaseURL          string
	SendMinInterval       time.Duration
	MaxUploadBytes        int64
	PendingReplayEnabled  bool
	PendingReplayTTL      time.Duration
	PendingReplayMaxItems int
	ControlCommandEnabled bool
	ControlCommandPrefix  string

	DingTalkEnabled bool
	DingTalkURL     string
	DingTalkSecret  string
}

func Load() Config {
	maxMB := envInt("MAX_UPLOAD_MB", 50)
	if maxMB <= 0 {
		maxMB = 50
	}
	intervalMs := envInt("SEND_MIN_INTERVAL_MS", 300)
	if intervalMs < 0 {
		intervalMs = 0
	}
	replayTTLMin := envInt("PENDING_REPLAY_TTL_MINUTES", 120)
	if replayTTLMin <= 0 {
		replayTTLMin = 120
	}
	replayMax := envInt("PENDING_REPLAY_MAX_ITEMS", 20)
	if replayMax <= 0 {
		replayMax = 20
	}

	return Config{
		ListenAddr:            envString("LISTEN_ADDR", ":8080"),
		APIHost:               normalizeHost(envString("API_HOST", "")),
		AdminHost:             normalizeHost(envString("ADMIN_HOST", "")),
		DataDir:               envString("DATA_DIR", "./data"),
		MasterKey:             strings.TrimSpace(os.Getenv("MASTER_KEY")),
		AdminRequireMTLS:      envBool("ADMIN_REQUIRE_MTLS", true),
		AdminDevToken:         strings.TrimSpace(os.Getenv("ADMIN_DEV_TOKEN")),
		ILinkBaseURL:          strings.TrimRight(envString("ILINK_BASE_URL", "https://ilinkai.weixin.qq.com"), "/"),
		SendMinInterval:       time.Duration(intervalMs) * time.Millisecond,
		MaxUploadBytes:        int64(maxMB) * 1024 * 1024,
		PendingReplayEnabled:  envBool("PENDING_REPLAY_ENABLED", true),
		PendingReplayTTL:      time.Duration(replayTTLMin) * time.Minute,
		PendingReplayMaxItems: replayMax,
		ControlCommandEnabled: envBool("CONTROL_COMMAND_ENABLED", true),
		ControlCommandPrefix:  envString("CONTROL_COMMAND_PREFIX", "/wxr"),
		DingTalkEnabled:       envBool("DING_TALK_ROBOT_ENABLED", true),
		DingTalkURL:           strings.TrimSpace(os.Getenv("DING_TALK_ROBOT_URL")),
		DingTalkSecret:        strings.TrimSpace(os.Getenv("DING_TALK_ROBOT_SECRET")),
	}
}

func normalizeHost(h string) string {
	h = strings.ToLower(strings.TrimSpace(h))
	h = strings.TrimPrefix(h, "https://")
	h = strings.TrimPrefix(h, "http://")
	if idx := strings.IndexByte(h, '/'); idx >= 0 {
		h = h[:idx]
	}
	if idx := strings.IndexByte(h, ':'); idx >= 0 {
		h = h[:idx]
	}
	return h
}

func envString(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func envInt(key string, fallback int) int {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return fallback
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return fallback
	}
	return n
}

func envBool(key string, fallback bool) bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv(key)))
	if v == "" {
		return fallback
	}
	switch v {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		return fallback
	}
}

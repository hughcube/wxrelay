package notify

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

type DingTalk struct {
	enabled    bool
	webhookURL string
	secret     string
	httpClient *http.Client

	mu       sync.Mutex
	lastSent map[string]time.Time
}

func NewDingTalk(enabled bool, webhookURL, secret string) *DingTalk {
	return &DingTalk{
		enabled:    enabled && strings.TrimSpace(webhookURL) != "",
		webhookURL: strings.TrimSpace(webhookURL),
		secret:     strings.TrimSpace(secret),
		httpClient: &http.Client{Timeout: 10 * time.Second},
		lastSent:   make(map[string]time.Time),
	}
}

func (d *DingTalk) Enabled() bool {
	return d != nil && d.enabled
}

// Sign computes DingTalk robot timestamp & HMAC-SHA256 signature.
func Sign(secret string, now time.Time) (timestamp string, sign string) {
	timestamp = strconv.FormatInt(now.UnixMilli(), 10)
	stringToSign := timestamp + "\n" + secret
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(stringToSign))
	sign = base64.StdEncoding.EncodeToString(mac.Sum(nil))
	return timestamp, sign
}

func (d *DingTalk) signedURL(now time.Time) string {
	if d.secret == "" {
		return d.webhookURL
	}
	ts, sig := Sign(d.secret, now)
	sep := "&"
	if !strings.Contains(d.webhookURL, "?") {
		sep = "?"
	}
	return fmt.Sprintf("%s%stimestamp=%s&sign=%s", d.webhookURL, sep, ts, url.QueryEscape(sig))
}

// SendMarkdown sends a markdown message to DingTalk with per-eventKey cooldown deduplication.
func (d *DingTalk) SendMarkdown(ctx context.Context, eventKey string, cooldown time.Duration, title, text string) (bool, error) {
	if !d.Enabled() {
		return false, nil
	}
	if eventKey != "" && cooldown > 0 {
		d.mu.Lock()
		if last, ok := d.lastSent[eventKey]; ok && time.Since(last) < cooldown {
			d.mu.Unlock()
			return false, nil
		}
		d.lastSent[eventKey] = time.Now()
		d.mu.Unlock()
	}

	payload := map[string]any{
		"msgtype": "markdown",
		"markdown": map[string]string{
			"title": title,
			"text":  text,
		},
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return false, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.signedURL(time.Now()), bytes.NewReader(raw))
	if err != nil {
		return false, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := d.httpClient.Do(req)
	if err != nil {
		d.rollbackCooldown(eventKey)
		return false, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		d.rollbackCooldown(eventKey)
		return false, fmt.Errorf("dingtalk HTTP %d: %s", resp.StatusCode, string(body))
	}
	var dtResp struct {
		ErrCode int    `json:"errcode"`
		ErrMsg  string `json:"errmsg"`
	}
	if err := json.Unmarshal(body, &dtResp); err != nil {
		d.rollbackCooldown(eventKey)
		return false, fmt.Errorf("dingtalk non-JSON response: %w (%s)", err, string(body))
	}
	if dtResp.ErrCode != 0 {
		d.rollbackCooldown(eventKey)
		return false, fmt.Errorf("dingtalk errcode=%d errmsg=%s", dtResp.ErrCode, dtResp.ErrMsg)
	}
	return true, nil
}

func (d *DingTalk) rollbackCooldown(eventKey string) {
	if eventKey == "" {
		return
	}
	d.mu.Lock()
	delete(d.lastSent, eventKey)
	d.mu.Unlock()
}

func (d *DingTalk) ResetCooldown(eventKey string) {
	d.rollbackCooldown(eventKey)
}

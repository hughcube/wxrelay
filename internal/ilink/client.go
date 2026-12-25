package ilink

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

var (
	ErrUpstreamSessionExpired = errors.New("upstream wechat session expired (-14)")
	ErrUpstreamContextInvalid = errors.New("upstream wechat context_token expired or rate-limited (-2)")
)

const (
	DefaultBaseURL   = "https://ilinkai.weixin.qq.com"
	CDNUploadBaseURL = "https://novac2c.cdn.weixin.qq.com/c2c/upload"
	BotType          = "3"

	// Aligned with official @tencent-weixin/openclaw-weixin v2.1.10
	ChannelVersion   = "2.1.10"
	AppClientVersion = "131338"

	MessageTypeUser = 1
	MessageTypeBot  = 2

	MessageStateFinish = 2

	ItemTypeText  = 1
	ItemTypeImage = 2
	ItemTypeVoice = 3
	ItemTypeFile  = 4
	ItemTypeVideo = 5

	UploadMediaImage = 1
	UploadMediaFile  = 3

	RetSessionExpired = -14
	RetContextInvalid = -2
)

type CDNMedia struct {
	EncryptQueryParam string `json:"encrypt_query_param,omitempty"`
	AESKey            string `json:"aes_key,omitempty"`
	EncryptType       int    `json:"encrypt_type,omitempty"`
}

type TextItem struct {
	Text string `json:"text,omitempty"`
}

type ImageItem struct {
	Media   *CDNMedia `json:"media,omitempty"`
	MidSize int       `json:"mid_size,omitempty"`
}

type FileItem struct {
	Media    *CDNMedia `json:"media,omitempty"`
	FileName string    `json:"file_name,omitempty"`
	MD5      string    `json:"md5,omitempty"`
	Len      string    `json:"len,omitempty"`
}

type MessageItem struct {
	Type      int        `json:"type,omitempty"`
	TextItem  *TextItem  `json:"text_item,omitempty"`
	ImageItem *ImageItem `json:"image_item,omitempty"`
	FileItem  *FileItem  `json:"file_item,omitempty"`
}

type WeixinMessage struct {
	FromUserID   string        `json:"from_user_id"`
	ToUserID     string        `json:"to_user_id"`
	ClientID     string        `json:"client_id"`
	MessageType  int           `json:"message_type"`
	MessageState int           `json:"message_state"`
	ItemList     []MessageItem `json:"item_list,omitempty"`
	ContextToken string        `json:"context_token,omitempty"`
}

type QRCodeResponse struct {
	QRCode           string `json:"qrcode"`
	QRCodeImgContent string `json:"qrcode_img_content"`
}

type QRStatusResponse struct {
	Status      string `json:"status"`
	BotToken    string `json:"bot_token,omitempty"`
	ILinkBotID  string `json:"ilink_bot_id,omitempty"`
	BaseURL     string `json:"baseurl,omitempty"`
	ILinkUserID string `json:"ilink_user_id,omitempty"`
}

type GetUpdatesMeta struct {
	Ret                  int    `json:"ret"`
	ErrCode              int    `json:"errcode"`
	ErrMsg               string `json:"errmsg"`
	GetUpdatesBuf        string `json:"get_updates_buf"`
	LongPollingTimeoutMs int    `json:"longpolling_timeout_ms"`
	Msgs                 []struct {
		FromUserID   string `json:"from_user_id"`
		MessageType  int    `json:"message_type"`
		ContextToken string `json:"context_token"`
	} `json:"msgs"`
}

type BaseResponse struct {
	Ret     int    `json:"ret"`
	ErrCode int    `json:"errcode"`
	ErrMsg  string `json:"errmsg"`
}

func (r *BaseResponse) IsOK() bool {
	return r == nil || (r.Ret == 0 && r.ErrCode == 0)
}

func (r *BaseResponse) EffectiveCode() int {
	if r == nil {
		return 0
	}
	if r.Ret != 0 {
		return r.Ret
	}
	return r.ErrCode
}

func (r *BaseResponse) IsSessionExpired() bool {
	return r != nil && (r.Ret == RetSessionExpired || r.ErrCode == RetSessionExpired)
}

func (r *BaseResponse) IsContextInvalid() bool {
	return r != nil && (r.Ret == RetContextInvalid || r.ErrCode == RetContextInvalid)
}

func (m *GetUpdatesMeta) IsOK() bool {
	return m == nil || (m.Ret == 0 && m.ErrCode == 0)
}

func (m *GetUpdatesMeta) IsSessionExpired() bool {
	return m != nil && (m.Ret == RetSessionExpired || m.ErrCode == RetSessionExpired)
}

func (r *GetUploadURLResponse) IsOK() bool {
	return r == nil || (r.Ret == 0 && r.ErrCode == 0)
}

func (r *GetUploadURLResponse) IsSessionExpired() bool {
	return r != nil && (r.Ret == RetSessionExpired || r.ErrCode == RetSessionExpired)
}

func (r *GetUploadURLResponse) IsContextInvalid() bool {
	return r != nil && (r.Ret == RetContextInvalid || r.ErrCode == RetContextInvalid)
}

func (r *GetUploadURLResponse) EffectiveCode() int {
	if r == nil {
		return 0
	}
	if r.Ret != 0 {
		return r.Ret
	}
	return r.ErrCode
}

func ParseBaseResponse(raw []byte) (*BaseResponse, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return &BaseResponse{Ret: 0}, nil
	}
	var resp BaseResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

type GetUploadURLRequest struct {
	FileKey     string `json:"filekey"`
	MediaType   int    `json:"media_type"`
	ToUserID    string `json:"to_user_id"`
	RawSize     int    `json:"rawsize"`
	FileSize    int    `json:"filesize"`
	RawFileMD5  string `json:"rawfilemd5"`
	AESKey      string `json:"aeskey"`
	NoNeedThumb bool   `json:"no_need_thumb"`
}

type GetUploadURLResponse struct {
	Ret           int    `json:"ret"`
	ErrCode       int    `json:"errcode"`
	ErrMsg        string `json:"errmsg"`
	UploadParam   string `json:"upload_param,omitempty"`
	UploadFullURL string `json:"upload_full_url,omitempty"`
}

type UploadResult struct {
	CDNMedia      CDNMedia
	EncryptedSize int
	RawSize       int
	RawMD5        string
}

type Client struct {
	httpClient *http.Client
	cdnBaseURL string
}

func defaultTransport() *http.Transport {
	return &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   15 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          64,
		MaxIdleConnsPerHost:   16,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 2 * time.Second,
	}
}

func NewClient() *Client {
	// Keep Client.Timeout = 0 so long-polling (up to 120s) and large CDN uploads
	// are governed exclusively by per-request context.WithTimeout.
	return &Client{
		httpClient: &http.Client{
			Timeout:   0,
			Transport: defaultTransport(),
		},
		cdnBaseURL: CDNUploadBaseURL,
	}
}

func NewClientWithHTTP(hc *http.Client, cdnBaseURL string) *Client {
	if hc == nil {
		hc = &http.Client{
			Timeout:   0,
			Transport: defaultTransport(),
		}
	}
	if cdnBaseURL == "" {
		cdnBaseURL = CDNUploadBaseURL
	}
	return &Client{httpClient: hc, cdnBaseURL: cdnBaseURL}
}

// CloseIdleConnections evicts cached HTTP/1.1 & HTTP/2 connections (used when long-polling stalls).
func (c *Client) CloseIdleConnections() {
	if c != nil && c.httpClient != nil {
		c.httpClient.CloseIdleConnections()
	}
}

func (c *Client) FetchQRCode(ctx context.Context, baseURL string) (*QRCodeResponse, error) {
	if baseURL == "" {
		baseURL = DefaultBaseURL
	}
	u := strings.TrimRight(baseURL, "/") + "/ilink/bot/get_bot_qrcode?bot_type=" + BotType
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("get_bot_qrcode HTTP %d: %s", resp.StatusCode, string(body))
	}
	var out QRCodeResponse
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("parse qrcode resp: %w", err)
	}
	return &out, nil
}

func (c *Client) PollQRStatus(ctx context.Context, baseURL, qrcode string) (*QRStatusResponse, error) {
	if baseURL == "" {
		baseURL = DefaultBaseURL
	}
	u := strings.TrimRight(baseURL, "/") + "/ilink/bot/get_qrcode_status?qrcode=" + url.QueryEscape(qrcode)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("iLink-App-ClientVersion", "1")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("get_qrcode_status HTTP %d: %s", resp.StatusCode, string(body))
	}
	var out QRStatusResponse
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("parse qr status: %w", err)
	}
	return &out, nil
}

func (c *Client) setCommonHeaders(req *http.Request, token string) {
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("AuthorizationType", "ilink_bot_token")
	req.Header.Set("X-WECHAT-UIN", RandomWechatUIN())
	req.Header.Set("iLink-App-Id", "bot")
	req.Header.Set("iLink-App-ClientVersion", AppClientVersion)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
}

// RawPost forwards an unmodified JSON body to upstream, returning raw status, content-type, and body bytes.
func (c *Client) RawPost(ctx context.Context, baseURL, path, token string, rawBody []byte) (int, string, []byte, error) {
	if baseURL == "" {
		baseURL = DefaultBaseURL
	}
	u := strings.TrimRight(baseURL, "/") + "/" + strings.TrimLeft(path, "/")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(rawBody))
	if err != nil {
		return 0, "", nil, err
	}
	c.setCommonHeaders(req, token)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return 0, "", nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return resp.StatusCode, resp.Header.Get("Content-Type"), nil, err
	}
	return resp.StatusCode, resp.Header.Get("Content-Type"), body, nil
}

func (c *Client) postJSON(ctx context.Context, baseURL, path, token string, payload map[string]any) ([]byte, error) {
	if _, ok := payload["base_info"]; !ok {
		payload["base_info"] = map[string]string{"channel_version": ChannelVersion}
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	status, _, body, err := c.RawPost(ctx, baseURL, path, token, raw)
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, fmt.Errorf("%s HTTP %d: %s", path, status, string(body))
	}
	return body, nil
}

func (c *Client) GetUpdatesRaw(ctx context.Context, baseURL, token, buf string) ([]byte, *GetUpdatesMeta, error) {
	raw, err := c.postJSON(ctx, baseURL, "/ilink/bot/getupdates", token, map[string]any{
		"get_updates_buf": buf,
	})
	if err != nil {
		return nil, nil, err
	}
	var meta GetUpdatesMeta
	if err := json.Unmarshal(raw, &meta); err != nil {
		return raw, nil, fmt.Errorf("parse getupdates meta: %w", err)
	}
	return raw, &meta, nil
}

func (c *Client) NotifyStart(ctx context.Context, baseURL, token string) (*BaseResponse, error) {
	raw, err := c.postJSON(ctx, baseURL, "/ilink/bot/msg/notifystart", token, map[string]any{})
	if err != nil {
		return nil, err
	}
	resp, err := ParseBaseResponse(raw)
	if err != nil {
		return nil, fmt.Errorf("parse notifystart resp: %w", err)
	}
	return resp, nil
}

func (c *Client) NotifyStop(ctx context.Context, baseURL, token string) (*BaseResponse, error) {
	raw, err := c.postJSON(ctx, baseURL, "/ilink/bot/msg/notifystop", token, map[string]any{})
	if err != nil {
		return nil, err
	}
	resp, err := ParseBaseResponse(raw)
	if err != nil {
		return nil, fmt.Errorf("parse notifystop resp: %w", err)
	}
	return resp, nil
}

func (c *Client) SendMessage(ctx context.Context, baseURL, token string, msg WeixinMessage) (*BaseResponse, []byte, error) {
	raw, err := c.postJSON(ctx, baseURL, "/ilink/bot/sendmessage", token, map[string]any{
		"msg": msg,
	})
	if err != nil {
		return nil, nil, err
	}
	resp, err := ParseBaseResponse(raw)
	if err != nil {
		return nil, raw, fmt.Errorf("parse sendmessage resp: %w", err)
	}
	return resp, raw, nil
}

func (c *Client) GetUploadURL(ctx context.Context, baseURL, token string, req GetUploadURLRequest) (*GetUploadURLResponse, error) {
	raw, err := c.postJSON(ctx, baseURL, "/ilink/bot/getuploadurl", token, map[string]any{
		"filekey":       req.FileKey,
		"media_type":    req.MediaType,
		"to_user_id":    req.ToUserID,
		"rawsize":       req.RawSize,
		"filesize":      req.FileSize,
		"rawfilemd5":    req.RawFileMD5,
		"aeskey":        req.AESKey,
		"no_need_thumb": req.NoNeedThumb,
	})
	if err != nil {
		return nil, err
	}
	var resp GetUploadURLResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, fmt.Errorf("parse getuploadurl resp: %w", err)
	}
	return &resp, nil
}

func (c *Client) ResolveCDNUploadURL(resp *GetUploadURLResponse, fileKey string) string {
	if resp == nil {
		return ""
	}
	if resp.UploadFullURL != "" {
		return resp.UploadFullURL
	}
	if resp.UploadParam != "" {
		return fmt.Sprintf("%s?encrypted_query_param=%s&filekey=%s",
			strings.TrimRight(c.cdnBaseURL, "/"),
			url.QueryEscape(resp.UploadParam),
			url.QueryEscape(fileKey),
		)
	}
	return ""
}

// UploadMedia encrypts raw bytes with AES-128-ECB, fetches presigned upload URL, and uploads to WeChat CDN.
func (c *Client) UploadMedia(ctx context.Context, baseURL, token, toUserID string, data []byte, mediaType int) (*UploadResult, error) {
	if mediaType != UploadMediaImage && mediaType != UploadMediaFile {
		mediaType = UploadMediaFile
	}
	aesKeyBytes, err := RandomBytes(16)
	if err != nil {
		return nil, err
	}
	aesKeyHex := hex.EncodeToString(aesKeyBytes)
	fileKey, err := RandomHex(16)
	if err != nil {
		return nil, err
	}

	rawMD5 := MD5Hex(data)
	encrypted, err := EncryptAESECB(data, aesKeyBytes)
	if err != nil {
		return nil, err
	}

	upResp, err := c.GetUploadURL(ctx, baseURL, token, GetUploadURLRequest{
		FileKey:     fileKey,
		MediaType:   mediaType,
		ToUserID:    toUserID,
		RawSize:     len(data),
		FileSize:    len(encrypted),
		RawFileMD5:  rawMD5,
		AESKey:      aesKeyHex,
		NoNeedThumb: true,
	})
	if err != nil {
		return nil, err
	}
	if upResp.IsSessionExpired() {
		return nil, ErrUpstreamSessionExpired
	}
	if upResp.IsContextInvalid() {
		return nil, ErrUpstreamContextInvalid
	}
	if !upResp.IsOK() {
		return nil, fmt.Errorf("getuploadurl ret=%d errcode=%d errmsg=%s", upResp.Ret, upResp.ErrCode, upResp.ErrMsg)
	}

	cdnURL := c.ResolveCDNUploadURL(upResp, fileKey)
	if cdnURL == "" {
		return nil, fmt.Errorf("getuploadurl returned empty upload url")
	}

	const maxAttempts = 3
	var downloadParam string
	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if attempt > 1 {
			backoff := time.Duration(attempt-1) * 750 * time.Millisecond
			select {
			case <-time.After(backoff):
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}

		reqCtx := ctx
		var reqCancel context.CancelFunc
		if _, hasDeadline := ctx.Deadline(); !hasDeadline {
			reqCtx, reqCancel = context.WithTimeout(ctx, 120*time.Second)
		}

		cdnReq, err := http.NewRequestWithContext(reqCtx, http.MethodPost, cdnURL, bytes.NewReader(encrypted))
		if err != nil {
			if reqCancel != nil {
				reqCancel()
			}
			return nil, err
		}
		cdnReq.Header.Set("Content-Type", "application/octet-stream")
		cdnRes, err := c.httpClient.Do(cdnReq)
		if err != nil {
			if reqCancel != nil {
				reqCancel()
			}
			lastErr = fmt.Errorf("cdn upload attempt %d: %w", attempt, err)
			continue
		}

		param := cdnRes.Header.Get("x-encrypted-param")
		if param == "" {
			param = cdnRes.Header.Get("x-encrypted-query-param")
		}
		errHdr := cdnRes.Header.Get("x-error-message")
		errBody, _ := io.ReadAll(io.LimitReader(cdnRes.Body, 4096))
		cdnRes.Body.Close()
		if reqCancel != nil {
			reqCancel()
		}

		if cdnRes.StatusCode >= 200 && cdnRes.StatusCode < 300 && param != "" {
			downloadParam = param
			lastErr = nil
			break
		}
		if cdnRes.StatusCode >= 400 && cdnRes.StatusCode < 500 && cdnRes.StatusCode != http.StatusTooManyRequests {
			return nil, fmt.Errorf("cdn upload HTTP %d: %s %s", cdnRes.StatusCode, errHdr, string(errBody))
		}
		if param == "" && cdnRes.StatusCode >= 200 && cdnRes.StatusCode < 300 {
			lastErr = fmt.Errorf("cdn upload attempt %d missing x-encrypted-param header", attempt)
			continue
		}
		lastErr = fmt.Errorf("cdn upload attempt %d HTTP %d: %s %s", attempt, cdnRes.StatusCode, errHdr, string(errBody))
	}
	if downloadParam == "" {
		if lastErr != nil {
			return nil, lastErr
		}
		return nil, fmt.Errorf("cdn upload failed without download param")
	}

	return &UploadResult{
		CDNMedia: CDNMedia{
			EncryptQueryParam: downloadParam,
			AESKey:            base64.StdEncoding.EncodeToString([]byte(aesKeyHex)),
			EncryptType:       1,
		},
		EncryptedSize: len(encrypted),
		RawSize:       len(data),
		RawMD5:        rawMD5,
	}, nil
}

func DetectUploadMediaType(filename, asType string) int {
	switch strings.ToLower(strings.TrimSpace(asType)) {
	case "image":
		return UploadMediaImage
	case "file":
		return UploadMediaFile
	}
	ext := strings.ToLower(filepath.Ext(filename))
	switch ext {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp", ".bmp":
		return UploadMediaImage
	default:
		return UploadMediaFile
	}
}

func BuildMediaItem(filename string, mediaType int, res *UploadResult) MessageItem {
	if mediaType == UploadMediaImage {
		return MessageItem{
			Type: ItemTypeImage,
			ImageItem: &ImageItem{
				Media:   &res.CDNMedia,
				MidSize: res.EncryptedSize,
			},
		}
	}
	return MessageItem{
		Type: ItemTypeFile,
		FileItem: &FileItem{
			Media:    &res.CDNMedia,
			FileName: filename,
			MD5:      res.RawMD5,
			Len:      strconv.Itoa(res.RawSize),
		},
	}
}

func NewClientID() string {
	r, _ := RandomHex(6)
	return fmt.Sprintf("wxrelay-%d-%s", time.Now().UnixMilli(), r)
}

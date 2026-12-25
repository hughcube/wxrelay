package relay

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	qrcode "github.com/skip2/go-qrcode"

	"github.com/hughcube/wxrelay/internal/config"
	"github.com/hughcube/wxrelay/internal/ilink"
	"github.com/hughcube/wxrelay/internal/notify"
	"github.com/hughcube/wxrelay/internal/store"
)

var (
	ErrNotLoggedIn    = errors.New("wechat bot is not logged in")
	ErrSessionExpired = errors.New("wechat session expired (ret=-14), please re-scan QR code")
	ErrNoContextToken = errors.New("no context_token available yet, send any message to ClawBot on WeChat first")
	ErrContextExpired = errors.New("wechat context_token expired or rate-limited (ret=-2)")
	ErrPollerReplaced = errors.New("getupdates poller superseded by a newer connection")
	ErrSendQueueFull  = errors.New("outbound send queue is full")
)

const chatHarnessGraceWindow = 35 * time.Second

type PendingItem struct {
	ID        string              `json:"id"`
	Source    string              `json:"source"`
	Summary   string              `json:"summary"`
	ToUserID  string              `json:"to_user_id"`
	Items     []ilink.MessageItem `json:"items"`
	Caption   string              `json:"caption,omitempty"`
	CreatedAt int64               `json:"created_at"`
}

type QRLoginSession struct {
	ID               string `json:"id"`
	Status           string `json:"status"` // wait | scaned | confirmed | expired | error
	QRCodeContent    string `json:"qrcode_content"`
	QRCodePNGDataURL string `json:"qrcode_png_data_url,omitempty"`
	Error            string `json:"error,omitempty"`
	StartedAt        int64  `json:"started_at"`
}

type StatusSnapshot struct {
	LoggedIn             bool     `json:"logged_in"`
	SessionExpired       bool     `json:"session_expired"`
	BotID                string   `json:"bot_id,omitempty"`
	OwnerUserID          string   `json:"owner_user_id,omitempty"`
	HasContextToken      bool     `json:"has_context_token"`
	ContextTokenAgeSec   int64    `json:"context_token_age_sec"`
	ContextTokenUpdated  int64    `json:"context_token_updated_at"`
	ChatHarnessOnline    bool     `json:"chat_harness_online"`
	ChatHarnessRemote    string   `json:"chat_harness_remote,omitempty"`
	PollerConflict       bool     `json:"poller_conflict"`
	PollerConflictPeers  []string `json:"poller_conflict_peers,omitempty"`
	SendQueueDepth       int      `json:"send_queue_depth"`
	PendingReplayEnabled bool     `json:"pending_replay_enabled"`
	PendingReplayCount   int      `json:"pending_replay_count"`
	HeartbeatOK          bool     `json:"heartbeat_ok"`
	LastHeartbeatAt      int64    `json:"last_heartbeat_at"`
	DingTalkEnabled      bool     `json:"dingtalk_enabled"`
}

type PushOutcome struct {
	OK             bool   `json:"ok"`
	QueuedReplay   bool   `json:"queued_replay,omitempty"`
	Code           string `json:"code,omitempty"`
	Message        string `json:"message,omitempty"`
	WeixinRet      int    `json:"weixin_ret,omitempty"`
	TokenAgeSec    int64  `json:"context_token_age_sec,omitempty"`
	CaptionWarning string `json:"caption_warning,omitempty"`
}

type sendJob struct {
	ctx     context.Context
	rawBody []byte // non-nil for transparent chat harness pass-through
	msg     *ilink.WeixinMessage
	respCh  chan sendJobResult
}

type sendJobResult struct {
	status      int
	contentType string
	rawBody     []byte
	baseResp    *ilink.BaseResponse
	err         error
}

type queuedChatBatch struct {
	raw       []byte
	createdAt time.Time
}

func decodeJSONUseNumber(raw []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	return dec.Decode(dst)
}

func marshalNoEscapeHTML(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

type Hub struct {
	cfg       config.Config
	store     *store.Store
	ilink     *ilink.Client
	dingtalk  *notify.DingTalk
	startedAt time.Time

	rootCtx        context.Context
	rootCancel     context.CancelFunc
	shutdownCtx    context.Context
	shutdownCancel context.CancelFunc

	// Upstream poller lifecycle
	pollerMu     sync.Mutex
	pollerGen    uint64
	pollerCancel context.CancelFunc
	pollerDone   chan struct{}

	// Upstream health & session state
	stateMu         sync.RWMutex
	sessionExpired  bool
	heartbeatOK     bool
	lastHeartbeatAt int64

	// Downstream single active chat harness poller
	chatMu           sync.Mutex
	chatEpoch        uint64
	chatActiveCancel context.CancelFunc
	chatActiveRemote string
	chatOnline       bool
	chatLastSeenAt   time.Time
	chatQueue        []queuedChatBatch
	chatNotify       chan struct{}
	conflictTimes    []time.Time
	conflictPeers    map[string]time.Time
	pollerConflict   bool

	// Outbound serialized send queue (high priority for chat harness, normal for push)
	highPriCh  chan sendJob
	lowPriCh   chan sendJob
	queueDepth atomic.Int32
	sendStopCh chan struct{}
	sendStopMu sync.Once
	senderDone chan struct{}

	// Encrypted disk-backed pending replay queue on ret=-2
	pendingMu    sync.Mutex
	pendingItems []PendingItem
	replaying    atomic.Bool
	replayAgain  atomic.Bool

	// Browser QR login session
	qrMu      sync.Mutex
	qrSession *QRLoginSession
	qrCancel  context.CancelFunc
}

func NewHub(cfg config.Config, st *store.Store, cli *ilink.Client, dt *notify.DingTalk) *Hub {
	rootCtx, rootCancel := context.WithCancel(context.Background())
	shutCtx, shutCancel := context.WithCancel(rootCtx)
	return &Hub{
		cfg:            cfg,
		store:          st,
		ilink:          cli,
		dingtalk:       dt,
		startedAt:      time.Now(),
		rootCtx:        rootCtx,
		rootCancel:     rootCancel,
		shutdownCtx:    shutCtx,
		shutdownCancel: shutCancel,
		chatNotify:     make(chan struct{}, 1),
		conflictPeers:  make(map[string]time.Time),
		highPriCh:      make(chan sendJob, 64),
		lowPriCh:       make(chan sendJob, 128),
		sendStopCh:     make(chan struct{}),
		senderDone:     make(chan struct{}),
		heartbeatOK:    true,
	}
}

func (h *Hub) Start() {
	h.loadPersistedPending()
	go h.runSendWorker()
	if _, ok := h.store.GetCredentials(); ok {
		h.restartUpstreamPoller()
	}
}

// BeginShutdown unblocks downstream long-polling getupdates handlers before httpServer.Shutdown
// so container restarts do not stall for 15s waiting on idle 30s polls.
func (h *Hub) BeginShutdown() {
	h.shutdownCancel()
}

// Stop gracefully stops the upstream poller and drains queued outbound sends.
// IMPORTANT: Does NOT send /ilink/bot/msg/notifystop on container restart/deploy,
// because notifystop tells Tencent the bot is offline and breaks active delivery.
// Only explicit Logout() sends notifystop.
func (h *Hub) Stop(drainTimeout time.Duration) {
	h.shutdownCancel()
	h.stopUpstreamPoller(false, 0)
	h.sendStopMu.Do(func() { close(h.sendStopCh) })

	select {
	case <-h.senderDone:
	case <-time.After(drainTimeout):
	}
	h.rootCancel()
}

func (h *Hub) Store() *store.Store {
	return h.store
}

func (h *Hub) ILink() *ilink.Client {
	return h.ilink
}

func (h *Hub) DingTalk() *notify.DingTalk {
	return h.dingtalk
}

func (h *Hub) upstreamBaseURL(creds store.Credentials) string {
	if creds.BaseURL != "" {
		return creds.BaseURL
	}
	return h.cfg.ILinkBaseURL
}

func (h *Hub) restartUpstreamPoller() {
	h.stopUpstreamPoller(false, 0)

	h.stateMu.Lock()
	h.sessionExpired = false
	h.heartbeatOK = true
	h.stateMu.Unlock()

	h.pollerMu.Lock()
	h.pollerGen++
	gen := h.pollerGen
	pCtx, pCancel := context.WithCancel(h.rootCtx)
	done := make(chan struct{})
	h.pollerCancel = pCancel
	h.pollerDone = done
	h.pollerMu.Unlock()

	go h.runUpstreamPoller(pCtx, done, gen)
}

func (h *Hub) stopUpstreamPoller(sendNotifyStop bool, expectedGen uint64) {
	h.pollerMu.Lock()
	if expectedGen != 0 && h.pollerGen != expectedGen {
		h.pollerMu.Unlock()
		return
	}
	cancel := h.pollerCancel
	done := h.pollerDone
	h.pollerCancel = nil
	h.pollerDone = nil
	h.pollerMu.Unlock()

	if cancel != nil {
		cancel()
		if done != nil {
			select {
			case <-done:
			case <-time.After(5 * time.Second):
			}
		}
	}

	if sendNotifyStop {
		if creds, ok := h.store.GetCredentials(); ok {
			ctx, c := context.WithTimeout(context.Background(), 5*time.Second)
			defer c()
			_, _ = h.ilink.NotifyStop(ctx, h.upstreamBaseURL(creds), creds.BotToken)
		}
	}
}

func (h *Hub) runUpstreamPoller(ctx context.Context, done chan struct{}, gen uint64) {
	defer close(done)

	creds, ok := h.store.GetCredentials()
	if !ok {
		return
	}
	baseURL := h.upstreamBaseURL(creds)

	// Declare active-receive state on startup with bounded retries (v2.1.10 liveness signal)
	for attempt := 1; attempt <= 3; attempt++ {
		startCtx, startCancel := context.WithTimeout(ctx, 10*time.Second)
		resp, err := h.ilink.NotifyStart(startCtx, baseURL, creds.BotToken)
		startCancel()
		if ctx.Err() != nil {
			return
		}
		if err == nil && resp.IsOK() {
			break
		}
		if err == nil && resp.IsSessionExpired() {
			h.handleSessionExpired("notifystart", gen)
			return
		}
		if err != nil {
			log.Printf("[upstream] notifystart attempt %d/3 error: %v", attempt, err)
		} else {
			log.Printf("[upstream] notifystart attempt %d/3 ret=%d errcode=%d errmsg=%s", attempt, resp.Ret, resp.ErrCode, resp.ErrMsg)
		}
		if attempt < 3 {
			select {
			case <-time.After(time.Duration(attempt) * time.Second):
			case <-ctx.Done():
				return
			}
		}
	}

	consecutiveErrors := 0
	consecutiveTimeouts := 0
	pollTimeout := 35 * time.Second

	for {
		select {
		case <-ctx.Done():
			return
		default:
		}

		buf := h.store.GetUpdatesBuf()
		reqCtx, reqCancel := context.WithTimeout(ctx, pollTimeout+10*time.Second)
		raw, meta, err := h.ilink.GetUpdatesRaw(reqCtx, baseURL, creds.BotToken, buf)
		reqCancel()

		if err != nil {
			if ctx.Err() != nil {
				return
			}
			// Client-side DeadlineExceeded exceeds upstream longpolling_timeout_ms + 10s,
			// indicating a stalled TCP/HTTP2 connection rather than a healthy idle 200 response.
			if errors.Is(err, context.DeadlineExceeded) {
				consecutiveTimeouts++
				h.ilink.CloseIdleConnections()
				backoff := time.Duration(minInt(consecutiveTimeouts, 5)) * time.Second
				log.Printf("[upstream] getupdates client deadline exceeded (%d): %v; reset idle conns, retry in %s", consecutiveTimeouts, err, backoff)
				if consecutiveTimeouts >= 3 {
					h.markHeartbeat(false)
					h.notifyUpstreamDegraded("getupdates", fmt.Sprintf("连续 %d 次长轮询客户端超时（疑似 TCP/HTTP2 连接黑洞），已重置连接池", consecutiveTimeouts))
				}
				select {
				case <-time.After(backoff):
				case <-ctx.Done():
					return
				}
				continue
			}
			consecutiveErrors++
			backoff := time.Duration(minInt(consecutiveErrors*2, 30)) * time.Second
			log.Printf("[upstream] getupdates error (%d): %v; retry in %s", consecutiveErrors, err, backoff)
			if consecutiveErrors >= 3 {
				h.markHeartbeat(false)
				h.notifyUpstreamDegraded("getupdates", fmt.Sprintf("连续 %d 次网络/请求失败：%v", consecutiveErrors, err))
			}
			select {
			case <-time.After(backoff):
			case <-ctx.Done():
				return
			}
			continue
		}

		if meta != nil && meta.IsSessionExpired() {
			h.handleSessionExpired("getupdates", gen)
			return
		}
		if meta != nil && !meta.IsOK() {
			consecutiveErrors++
			backoff := time.Duration(minInt(consecutiveErrors*2, 30)) * time.Second
			log.Printf("[upstream] getupdates business error (%d): ret=%d errcode=%d errmsg=%s; retry in %s",
				consecutiveErrors, meta.Ret, meta.ErrCode, meta.ErrMsg, backoff)
			if consecutiveErrors >= 3 {
				h.markHeartbeat(false)
				h.notifyUpstreamDegraded("getupdates", fmt.Sprintf("连续 %d 次业务错误：ret=%d errcode=%d errmsg=%s",
					consecutiveErrors, meta.Ret, meta.ErrCode, meta.ErrMsg))
			}
			select {
			case <-time.After(backoff):
			case <-ctx.Done():
				return
			}
			continue
		}

		// Healthy getupdates response doubles as real-time 35s liveness heartbeat
		consecutiveErrors = 0
		consecutiveTimeouts = 0
		h.markHeartbeat(true)
		h.dingtalk.ResetCooldown("upstream_degraded:getupdates")

		if meta != nil {
			if meta.LongPollingTimeoutMs >= 5000 && meta.LongPollingTimeoutMs <= 120000 {
				pollTimeout = time.Duration(meta.LongPollingTimeoutMs) * time.Millisecond
			}
			if meta.GetUpdatesBuf != "" && meta.GetUpdatesBuf != buf {
				_ = h.store.SetUpdatesBuf(meta.GetUpdatesBuf)
			}

			// Side-tap: capture latest context_token per user from ANY inbound user message
			tokenUpdated := false
			tokenChanged := false
			for _, m := range meta.Msgs {
				if m.FromUserID != "" && m.ContextToken != "" && (m.MessageType == ilink.MessageTypeUser || m.MessageType == 0) {
					changed, err := h.store.UpdateContextToken(m.FromUserID, m.ContextToken)
					if err == nil {
						tokenUpdated = true
						if changed {
							tokenChanged = true
						}
					}
				}
			}
			// Filter dedicated WxRelay control commands (e.g. /wxr) BEFORE forwarding to chat harness
			var forwardRaw []byte
			var ctrlCmds []parsedControlCmd
			var ctrlPrefix string
			if len(meta.Msgs) > 0 {
				forwardRaw, ctrlCmds, ctrlPrefix = h.filterControlCommands(raw)
			}

			// Dispatch intercepted local control replies on highPriCh BEFORE lowPriCh replay
			hasReplayCmd := false
			for _, cmd := range ctrlCmds {
				if cmd.Command == "replay" {
					hasReplayCmd = true
				}
				go h.executeControlCommand(cmd, ctrlPrefix)
			}

			if tokenUpdated {
				h.dingtalk.ResetCooldown("context_expired")
				if !hasReplayCmd {
					go h.flushPendingReplay()
				}
			}

			// Forward unmodified raw JSON bytes (or filtered batch) to the active chat harness
			if len(forwardRaw) > 0 {
				log.Printf("[upstream] getupdates received %d msg(s), context_token_updated=%v changed=%v control_intercepted=%d",
					len(meta.Msgs), tokenUpdated, tokenChanged, len(ctrlCmds))
				h.enqueueForChatHarness(forwardRaw)
			} else if len(ctrlCmds) > 0 {
				log.Printf("[upstream] getupdates intercepted %d control cmd(s), context_token_updated=%v (not forwarded to chat harness)",
					len(ctrlCmds), tokenUpdated)
			}
		}
	}
}

func (h *Hub) markHeartbeat(ok bool) {
	h.stateMu.Lock()
	h.heartbeatOK = ok
	h.lastHeartbeatAt = time.Now().Unix()
	h.stateMu.Unlock()
}

func (h *Hub) handleSessionExpired(source string, expectedGen uint64) {
	if expectedGen == 0 {
		h.pollerMu.Lock()
		expectedGen = h.pollerGen
		h.pollerMu.Unlock()
	}

	h.stateMu.Lock()
	already := h.sessionExpired
	h.sessionExpired = true
	h.heartbeatOK = false
	h.stateMu.Unlock()

	if !already {
		log.Printf("[upstream] session expired (ret=-14) detected by %s; stopping upstream poller gen=%d", source, expectedGen)
		// Guard with expectedGen so a slow goroutine can never kill a freshly re-logged-in poller
		go h.stopUpstreamPoller(false, expectedGen)
	}

	adminURL := ""
	if h.cfg.AdminHost != "" {
		adminURL = "https://" + h.cfg.AdminHost
	}
	// Rely on DingTalk's own 1h cooldown (which rolls back automatically on network failure),
	// and retry up to 2 short times on transient network failures while session remains expired.
	go func() {
		body := fmt.Sprintf("### ⚠️ WxRelay 微信登录态已过期 (ret=-14)\n\n- **检测来源**：%s\n- **影响**：微信收发与推送已暂停熔断\n- **处理方式**：请打开管理页面重新扫码（无需重启容器，下游 Key 全部不变）", source)
		if adminURL != "" {
			body += fmt.Sprintf("\n- **管理入口**：[%s](%s)", adminURL, adminURL)
		}
		delays := []time.Duration{0, 15 * time.Second, 60 * time.Second}
		for i, d := range delays {
			if d > 0 {
				select {
				case <-time.After(d):
				case <-h.rootCtx.Done():
					return
				}
				if !h.IsSessionExpired() {
					return
				}
			}
			ctx, cancel := context.WithTimeout(h.rootCtx, 10*time.Second)
			_, err := h.dingtalk.SendMarkdown(ctx, "session_expired", time.Hour, "WxRelay 微信登录态已过期", body)
			cancel()
			if err == nil {
				return
			}
			log.Printf("[dingtalk] notify session_expired attempt %d/%d failed: %v", i+1, len(delays), err)
		}
	}()
}

func (h *Hub) notifyUpstreamDegraded(source, detail string) {
	bucket := "push"
	if source == "getupdates" {
		bucket = "getupdates"
	}
	eventKey := "upstream_degraded:" + bucket
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		body := fmt.Sprintf("### ⚠️ WxRelay 上游通道异常\n\n- **来源**：`%s`\n- **详情**：%s\n- **说明**：服务正在指数退避重试，如持续异常请检查服务器网络或微信接口状态", source, detail)
		_, err := h.dingtalk.SendMarkdown(ctx, eventKey, 30*time.Minute, "WxRelay 上游通道异常", body)
		if err != nil {
			log.Printf("[dingtalk] notify %s failed: %v", eventKey, err)
		}
	}()
}

// ── Downstream Single-Active Chat Harness Proxy ────────────

func (h *Hub) isChatHarnessActiveLocked() bool {
	if h.chatOnline {
		return true
	}
	return !h.chatLastSeenAt.IsZero() && time.Since(h.chatLastSeenAt) < chatHarnessGraceWindow
}

func (h *Hub) pruneChatQueueLocked(now time.Time) {
	if len(h.chatQueue) == 0 {
		return
	}
	cutoff := now.Add(-chatHarnessGraceWindow)
	kept := h.chatQueue[:0]
	for _, b := range h.chatQueue {
		if !b.createdAt.Before(cutoff) {
			kept = append(kept, b)
		}
	}
	if len(kept) > 100 {
		kept = kept[len(kept)-100:]
	}
	h.chatQueue = kept
}

func (h *Hub) popChatBatchLocked(now time.Time) ([]byte, bool) {
	h.pruneChatQueueLocked(now)
	if len(h.chatQueue) == 0 {
		return nil, false
	}
	batch := h.chatQueue[0]
	h.chatQueue[0] = queuedChatBatch{}
	h.chatQueue = h.chatQueue[1:]
	if len(h.chatQueue) > 0 {
		select {
		case h.chatNotify <- struct{}{}:
		default:
		}
	}
	return batch.raw, true
}

func (h *Hub) enqueueForChatHarness(raw []byte) {
	now := time.Now()
	cp := make([]byte, len(raw))
	copy(cp, raw)

	h.chatMu.Lock()
	h.pruneChatQueueLocked(now)
	if !h.isChatHarnessActiveLocked() {
		h.chatMu.Unlock()
		return
	}
	h.chatQueue = append(h.chatQueue, queuedChatBatch{raw: cp, createdAt: now})
	if len(h.chatQueue) > 100 {
		h.chatQueue = h.chatQueue[len(h.chatQueue)-100:]
	}
	h.chatMu.Unlock()

	select {
	case h.chatNotify <- struct{}{}:
	default:
	}
}

// WaitForChatUpdates implements single-active-poller takeover with epoch tracking,
// inter-poll grace-window buffering (zero dropped messages between consecutive polls),
// and shutdown awareness.
func (h *Hub) WaitForChatUpdates(ctx context.Context, remoteAddr string, waitTimeout time.Duration) ([]byte, error) {
	if _, ok := h.store.GetCredentials(); !ok {
		return nil, ErrNotLoggedIn
	}
	if h.IsSessionExpired() {
		return nil, ErrSessionExpired
	}

	myCtx, myCancel := context.WithCancel(ctx)
	defer myCancel()

	h.chatMu.Lock()
	h.chatEpoch++
	myEpoch := h.chatEpoch
	replaced := false
	prevRemote := h.chatActiveRemote
	if h.chatActiveCancel != nil {
		replaced = true
		h.chatActiveCancel()
	}
	h.chatActiveCancel = myCancel
	h.chatActiveRemote = remoteAddr
	h.chatOnline = true
	h.chatLastSeenAt = time.Now()

	conflictTriggered := false
	var conflictPeersSnapshot []string
	if replaced {
		now := time.Now()
		cutoff := now.Add(-60 * time.Second)
		kept := h.conflictTimes[:0]
		for _, t := range h.conflictTimes {
			if t.After(cutoff) {
				kept = append(kept, t)
			}
		}
		kept = append(kept, now)
		h.conflictTimes = kept
		if prevRemote != "" {
			h.conflictPeers[prevRemote] = now
		}
		if remoteAddr != "" {
			h.conflictPeers[remoteAddr] = now
		}
		for peer, ts := range h.conflictPeers {
			if ts.Before(cutoff) {
				delete(h.conflictPeers, peer)
			}
		}
		if len(h.conflictTimes) >= 3 {
			h.pollerConflict = true
			conflictTriggered = true
			for peer := range h.conflictPeers {
				conflictPeersSnapshot = append(conflictPeersSnapshot, peer)
			}
		}
	} else {
		if len(h.conflictTimes) > 0 && time.Since(h.conflictTimes[len(h.conflictTimes)-1]) > 60*time.Second {
			h.pollerConflict = false
		}
	}
	h.chatMu.Unlock()

	if conflictTriggered {
		go h.notifyPollerConflict(conflictPeersSnapshot)
	}

	defer func() {
		h.chatMu.Lock()
		if h.chatEpoch == myEpoch {
			h.chatActiveCancel = nil
			h.chatOnline = false
			h.chatLastSeenAt = time.Now()
		}
		h.chatMu.Unlock()
	}()

	emptyResp := func() []byte {
		buf := h.store.GetUpdatesBuf()
		return []byte(fmt.Sprintf(`{"ret":0,"msgs":[],"get_updates_buf":%q}`, buf))
	}

	// Fast path: deliver an already-buffered non-expired batch immediately if still active
	h.chatMu.Lock()
	if h.chatEpoch == myEpoch && myCtx.Err() == nil && h.shutdownCtx.Err() == nil {
		if raw, ok := h.popChatBatchLocked(time.Now()); ok {
			h.chatMu.Unlock()
			return raw, nil
		}
	}
	h.chatMu.Unlock()

	if waitTimeout <= 0 {
		waitTimeout = 30 * time.Second
	}
	timer := time.NewTimer(waitTimeout)
	defer timer.Stop()

	for {
		select {
		case <-h.chatNotify:
			h.chatMu.Lock()
			if h.chatEpoch != myEpoch || myCtx.Err() != nil || h.shutdownCtx.Err() != nil {
				h.chatMu.Unlock()
				if h.shutdownCtx.Err() != nil {
					return emptyResp(), nil
				}
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				return nil, ErrPollerReplaced
			}
			if raw, ok := h.popChatBatchLocked(time.Now()); ok {
				h.chatMu.Unlock()
				return raw, nil
			}
			h.chatMu.Unlock()
		case <-timer.C:
			return emptyResp(), nil
		case <-h.shutdownCtx.Done():
			return emptyResp(), nil
		case <-myCtx.Done():
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, ErrPollerReplaced
		}
	}
}

func (h *Hub) notifyPollerConflict(peers []string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	body := fmt.Sprintf("### ⚠️ WxRelay 检测到主聊天双开冲突\n\n- **60 秒内多次抢占** `/ilink/bot/getupdates`\n- **来源地址**：`%v`\n- **建议**：请检查是否同时运行了多个主聊天客户端实例", peers)
	_, err := h.dingtalk.SendMarkdown(ctx, "poller_conflict", 10*time.Minute, "WxRelay 检测到主聊天双开冲突", body)
	if err != nil {
		log.Printf("[dingtalk] notify poller_conflict failed: %v", err)
	}
}

// ── Serialized Send Worker ─────────────────────────────────

func (h *Hub) runSendWorker() {
	defer close(h.senderDone)
	var lastSent time.Time

	process := func(job sendJob) {
		defer h.queueDepth.Add(-1)
		if h.cfg.SendMinInterval > 0 && !lastSent.IsZero() {
			if wait := h.cfg.SendMinInterval - time.Since(lastSent); wait > 0 {
				select {
				case <-time.After(wait):
				case <-job.ctx.Done():
					job.respCh <- sendJobResult{err: job.ctx.Err()}
					return
				}
			}
		}

		creds, ok := h.store.GetCredentials()
		if !ok {
			job.respCh <- sendJobResult{err: ErrNotLoggedIn}
			return
		}
		baseURL := h.upstreamBaseURL(creds)

		reqCtx := job.ctx
		var reqCancel context.CancelFunc
		if _, hasDeadline := job.ctx.Deadline(); !hasDeadline {
			reqCtx, reqCancel = context.WithTimeout(job.ctx, 25*time.Second)
		}

		if job.rawBody != nil {
			status, ct, body, err := h.ilink.RawPost(reqCtx, baseURL, "/ilink/bot/sendmessage", creds.BotToken, job.rawBody)
			if reqCancel != nil {
				reqCancel()
			}
			if err == nil {
				lastSent = time.Now()
			}
			job.respCh <- sendJobResult{status: status, contentType: ct, rawBody: body, err: err}
			return
		}

		resp, body, err := h.ilink.SendMessage(reqCtx, baseURL, creds.BotToken, *job.msg)
		if reqCancel != nil {
			reqCancel()
		}
		if err == nil {
			lastSent = time.Now()
		}
		job.respCh <- sendJobResult{status: 200, contentType: "application/json", rawBody: body, baseResp: resp, err: err}
	}

	for {
		// Prioritize chat harness responses over background pushes
		select {
		case job := <-h.highPriCh:
			process(job)
			continue
		default:
		}

		select {
		case job := <-h.highPriCh:
			process(job)
		case job := <-h.lowPriCh:
			process(job)
		case <-h.sendStopCh:
			// Cleanly drain remaining queued jobs before exit
			for {
				select {
				case job := <-h.highPriCh:
					process(job)
				case job := <-h.lowPriCh:
					process(job)
				default:
					return
				}
			}
		}
	}
}

// ensureProxySendDefaults preserves raw bytes whenever the downstream harness already provides
// base_info and context_token; only fills missing base_info or missing context_token defensively
// while preserving int64 precision (UseNumber) and unescaped HTML characters (<, >, &).
func (h *Hub) ensureProxySendDefaults(rawBody []byte) []byte {
	var top map[string]any
	if err := decodeJSONUseNumber(rawBody, &top); err != nil || top == nil {
		return rawBody
	}
	modified := false
	if _, hasBase := top["base_info"]; !hasBase {
		top["base_info"] = map[string]string{"channel_version": ilink.ChannelVersion}
		modified = true
	}
	if msgObj, ok := top["msg"].(map[string]any); ok && msgObj != nil {
		ct, _ := msgObj["context_token"].(string)
		if strings.TrimSpace(ct) == "" {
			toUID, _ := msgObj["to_user_id"].(string)
			if _, cachedTok, _ := h.store.GetContextTokenForUser(toUID); cachedTok != "" {
				msgObj["context_token"] = cachedTok
				modified = true
			}
		}
	}
	if !modified {
		return rawBody
	}
	out, err := marshalNoEscapeHTML(top)
	if err != nil {
		return rawBody
	}
	return out
}

func (h *Hub) ProxySendMessageRaw(ctx context.Context, rawBody []byte) (int, string, []byte, error) {
	if _, ok := h.store.GetCredentials(); !ok {
		return 0, "", nil, ErrNotLoggedIn
	}
	if h.IsSessionExpired() {
		return 200, "application/json; charset=utf-8",
			[]byte(fmt.Sprintf(`{"ret":%d,"errcode":%d,"errmsg":"wechat session expired"}`, ilink.RetSessionExpired, ilink.RetSessionExpired)),
			nil
	}

	outbound := h.ensureProxySendDefaults(rawBody)
	resCh := make(chan sendJobResult, 1)
	job := sendJob{ctx: ctx, rawBody: outbound, respCh: resCh}
	select {
	case h.highPriCh <- job:
		h.queueDepth.Add(1)
	default:
		h.notifyUpstreamDegraded("chat_proxy", "发送队列已满（highPriCh），主聊天回复被拒绝")
		return 0, "", nil, ErrSendQueueFull
	}
	select {
	case res := <-resCh:
		if res.err == nil && len(res.rawBody) > 0 {
			if parsed, err := ilink.ParseBaseResponse(res.rawBody); err == nil {
				if parsed.IsSessionExpired() {
					h.handleSessionExpired("chat_proxy", 0)
				} else if parsed.IsContextInvalid() {
					log.Printf("[ilink] chat_proxy sendmessage ret=%d errcode=%d errmsg=%s", parsed.Ret, parsed.ErrCode, parsed.ErrMsg)
					_, _, upd := h.store.GetContextToken()
					age := int64(0)
					if upd > 0 {
						age = time.Now().Unix() - upd
					}
					h.notifyContextExpired("chat-harness", "主聊天回复", false, parsed.EffectiveCode(), age)
				}
			}
		}
		return res.status, res.contentType, res.rawBody, res.err
	case <-ctx.Done():
		return 0, "", nil, ctx.Err()
	}
}

func (h *Hub) ProxyRawPost(ctx context.Context, path string, rawBody []byte) (int, string, []byte, error) {
	creds, ok := h.store.GetCredentials()
	if !ok {
		return 0, "", nil, ErrNotLoggedIn
	}
	if h.IsSessionExpired() {
		return 200, "application/json; charset=utf-8",
			[]byte(fmt.Sprintf(`{"ret":%d,"errcode":%d,"errmsg":"wechat session expired"}`, ilink.RetSessionExpired, ilink.RetSessionExpired)),
			nil
	}
	reqCtx := ctx
	var reqCancel context.CancelFunc
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		reqCtx, reqCancel = context.WithTimeout(ctx, 25*time.Second)
	}
	defer func() {
		if reqCancel != nil {
			reqCancel()
		}
	}()

	status, ct, body, err := h.ilink.RawPost(reqCtx, h.upstreamBaseURL(creds), path, creds.BotToken, rawBody)
	if err == nil && len(body) > 0 {
		if parsed, perr := ilink.ParseBaseResponse(body); perr == nil && parsed.IsSessionExpired() {
			h.handleSessionExpired("chat_proxy:"+path, 0)
		}
	}
	return status, ct, body, err
}

// ── Push Delivery & Encrypted Persistent Replay ────────────

// sendItemsOnce executes a single send attempt via lowPriCh without queuing or alerting.
func (h *Hub) sendItemsOnce(ctx context.Context, toUserID string, items []ilink.MessageItem) PushOutcome {
	if _, ok := h.store.GetCredentials(); !ok {
		return PushOutcome{OK: false, Code: "NOT_LOGGED_IN", Message: ErrNotLoggedIn.Error()}
	}
	if h.IsSessionExpired() {
		return PushOutcome{OK: false, Code: "SESSION_EXPIRED", Message: ErrSessionExpired.Error(), WeixinRet: ilink.RetSessionExpired}
	}

	resolvedUser, ctxToken, updatedAt := h.store.GetContextTokenForUser(toUserID)
	ageSec := int64(0)
	if updatedAt > 0 {
		ageSec = time.Now().Unix() - updatedAt
	}
	if resolvedUser == "" || ctxToken == "" {
		return PushOutcome{
			OK:          false,
			Code:        "NO_CONTEXT_TOKEN",
			Message:     ErrNoContextToken.Error(),
			TokenAgeSec: ageSec,
		}
	}

	msg := ilink.WeixinMessage{
		FromUserID:   "",
		ToUserID:     resolvedUser,
		ClientID:     ilink.NewClientID(),
		MessageType:  ilink.MessageTypeBot,
		MessageState: ilink.MessageStateFinish,
		ItemList:     items,
		ContextToken: ctxToken,
	}

	resCh := make(chan sendJobResult, 1)
	select {
	case h.lowPriCh <- sendJob{ctx: ctx, msg: &msg, respCh: resCh}:
		h.queueDepth.Add(1)
	default:
		return PushOutcome{OK: false, Code: "QUEUE_FULL", Message: ErrSendQueueFull.Error(), TokenAgeSec: ageSec}
	}

	var res sendJobResult
	select {
	case res = <-resCh:
	case <-ctx.Done():
		return PushOutcome{OK: false, Code: "CANCELED", Message: ctx.Err().Error(), TokenAgeSec: ageSec}
	}

	if res.err != nil {
		return PushOutcome{OK: false, Code: "UPSTREAM_ERROR", Message: res.err.Error(), TokenAgeSec: ageSec}
	}
	if res.baseResp.IsOK() {
		return PushOutcome{OK: true, TokenAgeSec: ageSec}
	}
	if res.baseResp.IsSessionExpired() {
		h.handleSessionExpired("push", 0)
		return PushOutcome{
			OK:          false,
			Code:        "SESSION_EXPIRED",
			Message:     ErrSessionExpired.Error(),
			WeixinRet:   res.baseResp.EffectiveCode(),
			TokenAgeSec: ageSec,
		}
	}
	if res.baseResp.IsContextInvalid() {
		codeVal := res.baseResp.EffectiveCode()
		return PushOutcome{
			OK:          false,
			Code:        "CONTEXT_TOKEN_EXPIRED",
			Message:     fmt.Sprintf("wechat sendmessage failed (code=%d errmsg=%s), send any message to ClawBot on WeChat to refresh", codeVal, res.baseResp.ErrMsg),
			WeixinRet:   codeVal,
			TokenAgeSec: ageSec,
		}
	}

	codeVal := res.baseResp.EffectiveCode()
	return PushOutcome{
		OK:          false,
		Code:        "UPSTREAM_BUSINESS_ERROR",
		Message:     fmt.Sprintf("wechat sendmessage rejected (ret=%d errcode=%d errmsg=%s)", res.baseResp.Ret, res.baseResp.ErrCode, res.baseResp.ErrMsg),
		WeixinRet:   codeVal,
		TokenAgeSec: ageSec,
	}
}

// PushItems sends text or media items via the shared queue, handling ret=-2 persistent replay & DingTalk alerts.
func (h *Hub) PushItems(ctx context.Context, source, summary, toUserID string, items []ilink.MessageItem) PushOutcome {
	return h.PushItemsWithCaption(ctx, source, summary, toUserID, items, "")
}

// PushItemsWithCaption sends items and optional follow-up caption text atomically with replay support.
func (h *Hub) PushItemsWithCaption(ctx context.Context, source, summary, toUserID string, items []ilink.MessageItem, caption string) PushOutcome {
	caption = strings.TrimSpace(caption)
	out := h.sendItemsOnce(ctx, toUserID, items)

	if out.OK {
		h.dingtalk.ResetCooldown("upstream_degraded:push")
		if caption != "" {
			capOut := h.sendItemsOnce(ctx, toUserID, []ilink.MessageItem{
				{Type: ilink.ItemTypeText, TextItem: &ilink.TextItem{Text: caption}},
			})
			if !capOut.OK {
				if capOut.Code == "NO_CONTEXT_TOKEN" || capOut.Code == "CONTEXT_TOKEN_EXPIRED" {
					q := h.maybeQueuePending(source, "附言", toUserID, []ilink.MessageItem{
						{Type: ilink.ItemTypeText, TextItem: &ilink.TextItem{Text: caption}},
					}, "")
					out.CaptionWarning = fmt.Sprintf("caption deferred (%s, queued_replay=%v)", capOut.Code, q)
				} else {
					out.CaptionWarning = fmt.Sprintf("caption send failed (%s): %s", capOut.Code, capOut.Message)
				}
				log.Printf("[push] source=%s caption warning: %s", source, out.CaptionWarning)
			}
		}
		return out
	}

	switch out.Code {
	case "NO_CONTEXT_TOKEN", "CONTEXT_TOKEN_EXPIRED":
		queued := h.maybeQueuePending(source, summary, toUserID, items, caption)
		out.QueuedReplay = queued
		retCode := out.WeixinRet
		if retCode == 0 {
			retCode = ilink.RetContextInvalid
		}
		h.notifyContextExpired(source, summary, queued, retCode, out.TokenAgeSec)
	case "UPSTREAM_ERROR", "UPSTREAM_BUSINESS_ERROR", "QUEUE_FULL":
		h.notifyUpstreamDegraded("push:"+source, fmt.Sprintf("%s -> %s: %s", summary, out.Code, out.Message))
	}
	return out
}

func (h *Hub) loadPersistedPending() {
	raw, err := h.store.LoadPendingJSON()
	if err != nil {
		log.Printf("[pending] load encrypted pending queue failed: %v", err)
		return
	}
	if len(raw) == 0 {
		return
	}
	var loaded []PendingItem
	if err := json.Unmarshal(raw, &loaded); err != nil {
		log.Printf("[pending] parse pending queue failed: %v", err)
		return
	}
	h.pendingMu.Lock()
	h.pendingItems = loaded
	before := len(h.pendingItems)
	h.prunePendingLocked()
	after := len(h.pendingItems)
	if before != after {
		h.persistPendingLocked()
	}
	h.pendingMu.Unlock()
	if after > 0 {
		log.Printf("[pending] restored %d pending replay item(s) from encrypted disk store", after)
	}
}

func (h *Hub) persistPendingLocked() {
	if len(h.pendingItems) == 0 {
		if err := h.store.SavePendingJSON(nil); err != nil {
			log.Printf("[pending] clear pending.enc failed: %v", err)
		}
		return
	}
	raw, err := json.Marshal(h.pendingItems)
	if err != nil {
		log.Printf("[pending] marshal pending queue failed: %v", err)
		return
	}
	if err := h.store.SavePendingJSON(raw); err != nil {
		log.Printf("[pending] save pending.enc failed: %v", err)
	}
}

func (h *Hub) maybeQueuePending(source, summary, toUserID string, items []ilink.MessageItem, caption string) bool {
	if !h.store.PendingReplayEnabled(h.cfg.PendingReplayEnabled) {
		return false
	}
	h.pendingMu.Lock()
	defer h.pendingMu.Unlock()
	h.prunePendingLocked()
	if len(h.pendingItems) >= h.cfg.PendingReplayMaxItems {
		dropped := h.pendingItems[0]
		h.pendingItems = h.pendingItems[1:]
		log.Printf("[pending] queue reached max (%d), evicted oldest item id=%s source=%s", h.cfg.PendingReplayMaxItems, dropped.ID, dropped.Source)
	}
	id, _ := ilink.RandomHex(6)
	h.pendingItems = append(h.pendingItems, PendingItem{
		ID:        id,
		Source:    source,
		Summary:   summary,
		ToUserID:  toUserID,
		Items:     items,
		Caption:   caption,
		CreatedAt: time.Now().Unix(),
	})
	h.persistPendingLocked()
	return true
}

func (h *Hub) prunePendingLocked() {
	if len(h.pendingItems) == 0 {
		return
	}
	cutoff := time.Now().Add(-h.cfg.PendingReplayTTL).Unix()
	kept := h.pendingItems[:0]
	for _, it := range h.pendingItems {
		if it.CreatedAt >= cutoff {
			kept = append(kept, it)
		}
	}
	h.pendingItems = kept
}

func isRetryableReplayCode(code string) bool {
	switch code {
	case "NO_CONTEXT_TOKEN", "CONTEXT_TOKEN_EXPIRED", "SESSION_EXPIRED", "UPSTREAM_ERROR", "QUEUE_FULL", "CANCELED", "NOT_LOGGED_IN":
		return true
	default:
		return false
	}
}

func (h *Hub) removePendingByIDLocked(id string) {
	for i, it := range h.pendingItems {
		if it.ID == id {
			h.pendingItems = append(h.pendingItems[:i], h.pendingItems[i+1:]...)
			return
		}
	}
}

func (h *Hub) replacePendingWithCaptionLocked(item PendingItem) PendingItem {
	capItem := PendingItem{
		ID:        item.ID + "_cap",
		Source:    item.Source,
		Summary:   "附言",
		ToUserID:  item.ToUserID,
		Items:     []ilink.MessageItem{{Type: ilink.ItemTypeText, TextItem: &ilink.TextItem{Text: item.Caption}}},
		CreatedAt: item.CreatedAt,
	}
	for i, it := range h.pendingItems {
		if it.ID == item.ID {
			h.pendingItems[i] = capItem
			return capItem
		}
	}
	h.pendingItems = append([]PendingItem{capItem}, h.pendingItems...)
	return capItem
}

func (h *Hub) flushPendingReplay() {
	_, _, _ = h.flushPendingReplaySync()
}

// flushPendingReplaySync replays persisted items one-by-one, only removing each item
// from pending.enc AFTER confirmed delivery so crashes/restarts never drop unsent items.
func (h *Hub) flushPendingReplaySync() (sent int, remaining int, alreadyRunning bool) {
	if !h.replaying.CompareAndSwap(false, true) {
		h.replayAgain.Store(true)
		return 0, h.pendingCountSnapshot(), true
	}
	defer func() {
		h.replaying.Store(false)
		if h.replayAgain.Swap(false) {
			go h.flushPendingReplay()
		}
	}()

	for {
		h.pendingMu.Lock()
		h.prunePendingLocked()
		if len(h.pendingItems) == 0 {
			h.persistPendingLocked()
			h.pendingMu.Unlock()
			if sent > 0 {
				log.Printf("[pending] replayed %d item(s), remaining=0", sent)
			}
			return sent, 0, false
		}
		item := h.pendingItems[0]
		h.pendingMu.Unlock()

		ctx, cancel := context.WithTimeout(h.rootCtx, 25*time.Second)
		out := h.sendItemsOnce(ctx, item.ToUserID, item.Items)
		cancel()

		if !out.OK {
			log.Printf("[pending] replay stopped at item id=%s code=%s msg=%s", item.ID, out.Code, out.Message)
			if isRetryableReplayCode(out.Code) {
				// Item remains safely persisted at head of pending.enc
				rem := h.pendingCountSnapshot()
				if sent > 0 {
					log.Printf("[pending] replayed %d item(s), remaining=%d", sent, rem)
				}
				return sent, rem, false
			}
			// Drop permanently rejected business error items so they do not poison the queue forever
			h.pendingMu.Lock()
			h.removePendingByIDLocked(item.ID)
			h.persistPendingLocked()
			h.pendingMu.Unlock()
			continue
		}

		sent++
		if item.Caption != "" {
			// Persist caption-only replacement BEFORE sending caption so a crash never duplicates main item or drops caption
			h.pendingMu.Lock()
			capItem := h.replacePendingWithCaptionLocked(item)
			h.persistPendingLocked()
			h.pendingMu.Unlock()

			cCtx, cCancel := context.WithTimeout(h.rootCtx, 25*time.Second)
			capOut := h.sendItemsOnce(cCtx, capItem.ToUserID, capItem.Items)
			cCancel()
			if !capOut.OK {
				log.Printf("[pending] replay caption stopped id=%s code=%s msg=%s", capItem.ID, capOut.Code, capOut.Message)
				if isRetryableReplayCode(capOut.Code) {
					return sent, h.pendingCountSnapshot(), false
				}
			}
			h.pendingMu.Lock()
			h.removePendingByIDLocked(capItem.ID)
			h.persistPendingLocked()
			h.pendingMu.Unlock()
		} else {
			h.pendingMu.Lock()
			h.removePendingByIDLocked(item.ID)
			h.persistPendingLocked()
			h.pendingMu.Unlock()
		}
	}
}

func (h *Hub) notifyContextExpired(source, summary string, queued bool, ret int, ageSec int64) {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		status := "未暂存（调用方需重试）"
		if queued {
			status = "已加密暂存，微信回复任意 1 个字后将自动补发"
		}
		ageStr := "未知"
		if ageSec > 0 {
			ageStr = fmt.Sprintf("%.1f 小时", float64(ageSec)/3600.0)
		}
		ctrlCfg := h.ControlCommandConfig()
		actionHint := "打开手机微信向 **微信ClawBot** 发送任意内容（如 `1`）即可刷新"
		if ctrlCfg.Enabled && ctrlCfg.Prefix != "" {
			actionHint = fmt.Sprintf("打开手机微信向 **微信ClawBot** 发送 `%s` 即可静默刷新并自动补发（不触发大模型回复）", ctrlCfg.Prefix)
		}
		body := fmt.Sprintf(
			"### ⏳ WxRelay 微信推送通道休眠 (ret=%d)\n\n- **触发来源**：`%s`\n- **待发内容**：%s\n- **距上次微信互动**：%s\n- **暂存状态**：%s\n- **操作**：%s",
			ret, source, summary, ageStr, status, actionHint,
		)
		_, err := h.dingtalk.SendMarkdown(ctx, "context_expired", 15*time.Minute, "WxRelay 推送通道休眠提醒", body)
		if err != nil {
			log.Printf("[dingtalk] notify context_expired failed: %v", err)
		}
	}()
}

// ── Media Upload Helpers ───────────────────────────────────

func (h *Hub) PresignUpload(ctx context.Context, req ilink.GetUploadURLRequest) (*ilink.GetUploadURLResponse, string, error) {
	creds, ok := h.store.GetCredentials()
	if !ok {
		return nil, "", ErrNotLoggedIn
	}
	if h.IsSessionExpired() {
		return nil, "", ErrSessionExpired
	}
	resolvedUser, ctxToken, updatedAt := h.store.GetContextTokenForUser(req.ToUserID)
	ageSec := int64(0)
	if updatedAt > 0 {
		ageSec = time.Now().Unix() - updatedAt
	}
	if resolvedUser == "" || ctxToken == "" {
		return nil, "", ErrNoContextToken
	}
	req.ToUserID = resolvedUser

	reqCtx := ctx
	var reqCancel context.CancelFunc
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		reqCtx, reqCancel = context.WithTimeout(ctx, 25*time.Second)
	}
	defer func() {
		if reqCancel != nil {
			reqCancel()
		}
	}()

	resp, err := h.ilink.GetUploadURL(reqCtx, h.upstreamBaseURL(creds), creds.BotToken, req)
	if err != nil {
		return nil, "", err
	}
	if resp.IsSessionExpired() {
		h.handleSessionExpired("presign", 0)
		return nil, "", ErrSessionExpired
	}
	if resp.IsContextInvalid() {
		h.notifyContextExpired("presign", "直传文件预签名", false, resp.EffectiveCode(), ageSec)
		return nil, "", ErrContextExpired
	}
	if !resp.IsOK() {
		return nil, "", fmt.Errorf("getuploadurl ret=%d errcode=%d errmsg=%s", resp.Ret, resp.ErrCode, resp.ErrMsg)
	}
	uploadURL := h.ilink.ResolveCDNUploadURL(resp, req.FileKey)
	if uploadURL == "" {
		return nil, "", fmt.Errorf("getuploadurl returned empty upload_url")
	}
	return resp, uploadURL, nil
}

func (h *Hub) UploadAndPushFile(ctx context.Context, source, toUserID, filename, asType, caption string, data []byte) PushOutcome {
	creds, ok := h.store.GetCredentials()
	if !ok {
		return PushOutcome{OK: false, Code: "NOT_LOGGED_IN", Message: ErrNotLoggedIn.Error()}
	}
	if h.IsSessionExpired() {
		return PushOutcome{OK: false, Code: "SESSION_EXPIRED", Message: ErrSessionExpired.Error(), WeixinRet: ilink.RetSessionExpired}
	}
	resolvedUser, ctxToken, updatedAt := h.store.GetContextTokenForUser(toUserID)
	ageSec := int64(0)
	if updatedAt > 0 {
		ageSec = time.Now().Unix() - updatedAt
	}
	if resolvedUser == "" || ctxToken == "" {
		h.notifyContextExpired(source, fmt.Sprintf("文件: %s (%d bytes)", filename, len(data)), false, ilink.RetContextInvalid, ageSec)
		return PushOutcome{OK: false, Code: "NO_CONTEXT_TOKEN", Message: ErrNoContextToken.Error(), TokenAgeSec: ageSec}
	}

	mediaType := ilink.DetectUploadMediaType(filename, asType)
	upRes, err := h.ilink.UploadMedia(ctx, h.upstreamBaseURL(creds), creds.BotToken, resolvedUser, data, mediaType)
	if err != nil {
		if errors.Is(err, ilink.ErrUpstreamSessionExpired) {
			h.handleSessionExpired("upload", 0)
			return PushOutcome{OK: false, Code: "SESSION_EXPIRED", Message: ErrSessionExpired.Error(), WeixinRet: ilink.RetSessionExpired, TokenAgeSec: ageSec}
		}
		if errors.Is(err, ilink.ErrUpstreamContextInvalid) {
			h.notifyContextExpired(source, fmt.Sprintf("文件: %s (%d bytes)", filename, len(data)), false, ilink.RetContextInvalid, ageSec)
			return PushOutcome{OK: false, Code: "CONTEXT_TOKEN_EXPIRED", Message: ErrContextExpired.Error(), WeixinRet: ilink.RetContextInvalid, TokenAgeSec: ageSec}
		}
		h.notifyUpstreamDegraded("upload:"+source, fmt.Sprintf("文件 %s 上传失败: %v", filename, err))
		return PushOutcome{OK: false, Code: "UPLOAD_FAILED", Message: err.Error(), TokenAgeSec: ageSec}
	}

	items := []ilink.MessageItem{ilink.BuildMediaItem(filename, mediaType, upRes)}
	return h.PushItemsWithCaption(ctx, source, fmt.Sprintf("文件: %s (%d bytes)", filename, len(data)), resolvedUser, items, caption)
}

// ── Browser QR Login Flow ──────────────────────────────────

func (h *Hub) StartQRLogin() (*QRLoginSession, error) {
	h.qrMu.Lock()
	if h.qrCancel != nil {
		h.qrCancel()
	}
	qrCtx, qrCancel := context.WithTimeout(h.rootCtx, 5*time.Minute)
	h.qrCancel = qrCancel
	h.qrMu.Unlock()

	fetchCtx, cancel := context.WithTimeout(qrCtx, 15*time.Second)
	qr, err := h.ilink.FetchQRCode(fetchCtx, h.cfg.ILinkBaseURL)
	cancel()
	if err != nil {
		qrCancel()
		return nil, err
	}

	pngBytes, err := qrcode.Encode(qr.QRCodeImgContent, qrcode.Medium, 256)
	pngDataURL := ""
	if err == nil {
		pngDataURL = "data:image/png;base64," + base64.StdEncoding.EncodeToString(pngBytes)
	}

	id, _ := ilink.RandomHex(6)
	sess := &QRLoginSession{
		ID:               id,
		Status:           "wait",
		QRCodeContent:    qr.QRCodeImgContent,
		QRCodePNGDataURL: pngDataURL,
		StartedAt:        time.Now().Unix(),
	}

	h.qrMu.Lock()
	h.qrSession = sess
	h.qrMu.Unlock()

	go h.pollQRLoginLoop(qrCtx, id, qr.QRCode)

	cp := *sess
	return &cp, nil
}

func (h *Hub) pollQRLoginLoop(ctx context.Context, sessionID, qrCode string) {
	for {
		select {
		case <-ctx.Done():
			h.updateQRSession(sessionID, "expired", "login timeout")
			return
		default:
		}

		pollCtx, cancel := context.WithTimeout(ctx, 35*time.Second)
		st, err := h.ilink.PollQRStatus(pollCtx, h.cfg.ILinkBaseURL, qrCode)
		cancel()

		if err != nil {
			if ctx.Err() != nil {
				return
			}
			time.Sleep(2 * time.Second)
			continue
		}

		switch st.Status {
		case "wait":
			time.Sleep(1 * time.Second)
		case "scaned":
			h.updateQRSession(sessionID, "scaned", "")
			time.Sleep(1 * time.Second)
		case "expired":
			h.updateQRSession(sessionID, "expired", "qrcode expired")
			return
		case "confirmed":
			if st.BotToken == "" {
				h.updateQRSession(sessionID, "error", "confirmed without bot_token")
				return
			}
			baseURL := st.BaseURL
			if baseURL == "" {
				baseURL = h.cfg.ILinkBaseURL
			}
			if err := h.store.SaveCredentials(store.Credentials{
				BotToken: st.BotToken,
				BaseURL:  baseURL,
				BotID:    st.ILinkBotID,
				UserID:   st.ILinkUserID,
			}); err != nil {
				h.updateQRSession(sessionID, "error", err.Error())
				return
			}
			h.dingtalk.ResetCooldown("session_expired")
			h.restartUpstreamPoller()
			h.updateQRSession(sessionID, "confirmed", "")
			return
		default:
			time.Sleep(1 * time.Second)
		}
	}
}

func (h *Hub) updateQRSession(sessionID, status, errMsg string) {
	h.qrMu.Lock()
	defer h.qrMu.Unlock()
	if h.qrSession == nil || h.qrSession.ID != sessionID {
		return
	}
	h.qrSession.Status = status
	h.qrSession.Error = errMsg
}

func (h *Hub) GetQRLoginSession() *QRLoginSession {
	h.qrMu.Lock()
	defer h.qrMu.Unlock()
	if h.qrSession == nil {
		return nil
	}
	cp := *h.qrSession
	return &cp
}

func (h *Hub) Logout() error {
	h.qrMu.Lock()
	if h.qrCancel != nil {
		h.qrCancel()
		h.qrCancel = nil
	}
	h.qrSession = nil
	h.qrMu.Unlock()

	h.stopUpstreamPoller(true, 0)
	if err := h.store.ClearCredentials(); err != nil {
		return err
	}
	h.pendingMu.Lock()
	h.pendingItems = nil
	h.persistPendingLocked()
	h.pendingMu.Unlock()

	h.stateMu.Lock()
	h.sessionExpired = false
	h.stateMu.Unlock()
	return nil
}

func (h *Hub) IsSessionExpired() bool {
	h.stateMu.RLock()
	defer h.stateMu.RUnlock()
	return h.sessionExpired
}

func (h *Hub) Status() StatusSnapshot {
	creds, loggedIn := h.store.GetCredentials()
	_, ctxTok, updatedAt := h.store.GetContextToken()
	ownerUID := h.store.OwnerUserID()
	ageSec := int64(0)
	if updatedAt > 0 {
		ageSec = time.Now().Unix() - updatedAt
	}

	h.stateMu.RLock()
	expired := h.sessionExpired
	hbOK := h.heartbeatOK
	lastHB := h.lastHeartbeatAt
	h.stateMu.RUnlock()

	h.chatMu.Lock()
	chatOnline := h.isChatHarnessActiveLocked()
	chatRemote := h.chatActiveRemote
	conflict := h.pollerConflict
	var peers []string
	if conflict {
		for p := range h.conflictPeers {
			peers = append(peers, p)
		}
	}
	h.chatMu.Unlock()

	h.pendingMu.Lock()
	h.prunePendingLocked()
	pendingCnt := len(h.pendingItems)
	h.pendingMu.Unlock()

	return StatusSnapshot{
		LoggedIn:             loggedIn,
		SessionExpired:       expired,
		BotID:                creds.BotID,
		OwnerUserID:          ownerUID,
		HasContextToken:      ctxTok != "",
		ContextTokenAgeSec:   ageSec,
		ContextTokenUpdated:  updatedAt,
		ChatHarnessOnline:    chatOnline,
		ChatHarnessRemote:    chatRemote,
		PollerConflict:       conflict,
		PollerConflictPeers:  peers,
		SendQueueDepth:       int(h.queueDepth.Load()),
		PendingReplayEnabled: h.store.PendingReplayEnabled(h.cfg.PendingReplayEnabled),
		PendingReplayCount:   pendingCnt,
		HeartbeatOK:          hbOK,
		LastHeartbeatAt:      lastHB,
		DingTalkEnabled:      h.dingtalk.Enabled(),
	}
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

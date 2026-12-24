package relay

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log"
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
	ErrNotLoggedIn     = errors.New("wechat bot is not logged in")
	ErrSessionExpired  = errors.New("wechat session expired (ret=-14), please re-scan QR code")
	ErrNoContextToken  = errors.New("no context_token available yet, send any message to ClawBot on WeChat first")
	ErrContextExpired  = errors.New("wechat context_token expired or rate-limited (ret=-2)")
	ErrPollerReplaced  = errors.New("getupdates poller superseded by a newer connection")
	ErrSendQueueFull   = errors.New("outbound send queue is full")
)

type PendingItem struct {
	ID        string              `json:"id"`
	Source    string              `json:"source"`
	Summary   string              `json:"summary"`
	ToUserID  string              `json:"to_user_id"`
	Items     []ilink.MessageItem `json:"-"`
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
	OK           bool   `json:"ok"`
	QueuedReplay bool   `json:"queued_replay,omitempty"`
	Code         string `json:"code,omitempty"`
	Message      string `json:"message,omitempty"`
	WeixinRet    int    `json:"weixin_ret,omitempty"`
	TokenAgeSec  int64  `json:"context_token_age_sec,omitempty"`
}

type sendJob struct {
	ctx      context.Context
	rawBody  []byte // non-nil for transparent chat harness pass-through
	msg      *ilink.WeixinMessage
	respCh   chan sendJobResult
}

type sendJobResult struct {
	status      int
	contentType string
	rawBody     []byte
	baseResp    *ilink.BaseResponse
	err         error
}

type Hub struct {
	cfg      config.Config
	store    *store.Store
	ilink    *ilink.Client
	dingtalk *notify.DingTalk

	rootCtx    context.Context
	rootCancel context.CancelFunc

	// Upstream poller lifecycle
	pollerMu     sync.Mutex
	pollerCancel context.CancelFunc
	pollerDone   chan struct{}

	// Upstream health & session state
	stateMu         sync.RWMutex
	sessionExpired  bool
	heartbeatOK     bool
	lastHeartbeatAt int64

	// Downstream single active chat harness poller
	chatMu            sync.Mutex
	chatEpoch         uint64
	chatActiveCancel  context.CancelFunc
	chatActiveRemote  string
	chatOnline        bool
	chatQueue         chan []byte
	conflictTimes     []time.Time
	conflictPeers     map[string]time.Time
	pollerConflict    bool

	// Outbound serialized send queue (high priority for chat harness, normal for push)
	highPriCh chan sendJob
	lowPriCh  chan sendJob
	queueDepth atomic.Int32
	senderDone chan struct{}

	// In-memory pending replay queue on ret=-2 (never persisted to disk)
	pendingMu    sync.Mutex
	pendingItems []PendingItem
	replaying    atomic.Bool

	// Browser QR login session
	qrMu      sync.Mutex
	qrSession *QRLoginSession
	qrCancel  context.CancelFunc
}

func NewHub(cfg config.Config, st *store.Store, cli *ilink.Client, dt *notify.DingTalk) *Hub {
	ctx, cancel := context.WithCancel(context.Background())
	return &Hub{
		cfg:           cfg,
		store:         st,
		ilink:         cli,
		dingtalk:      dt,
		rootCtx:       ctx,
		rootCancel:    cancel,
		chatQueue:     make(chan []byte, 100),
		conflictPeers: make(map[string]time.Time),
		highPriCh:     make(chan sendJob, 64),
		lowPriCh:      make(chan sendJob, 128),
		senderDone:    make(chan struct{}),
		heartbeatOK:   true,
	}
}

func (h *Hub) Start() {
	go h.runSendWorker()
	if _, ok := h.store.GetCredentials(); ok {
		h.restartUpstreamPoller()
	}
}

func (h *Hub) Stop(drainTimeout time.Duration) {
	h.stopUpstreamPoller(true)
	h.rootCancel()

	select {
	case <-h.senderDone:
	case <-time.After(drainTimeout):
	}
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
	h.stopUpstreamPoller(false)

	h.stateMu.Lock()
	h.sessionExpired = false
	h.stateMu.Unlock()

	h.pollerMu.Lock()
	pCtx, pCancel := context.WithCancel(h.rootCtx)
	done := make(chan struct{})
	h.pollerCancel = pCancel
	h.pollerDone = done
	h.pollerMu.Unlock()

	go h.runUpstreamPoller(pCtx, done)
}

func (h *Hub) stopUpstreamPoller(sendNotifyStop bool) {
	h.pollerMu.Lock()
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

func (h *Hub) runUpstreamPoller(ctx context.Context, done chan struct{}) {
	defer close(done)

	creds, ok := h.store.GetCredentials()
	if !ok {
		return
	}
	baseURL := h.upstreamBaseURL(creds)

	// Declare active-receive state on startup (v2.1.10 liveness signal)
	startCtx, startCancel := context.WithTimeout(ctx, 10*time.Second)
	if resp, err := h.ilink.NotifyStart(startCtx, baseURL, creds.BotToken); err != nil {
		log.Printf("[upstream] notifystart error: %v", err)
	} else if resp != nil && resp.Ret != 0 {
		log.Printf("[upstream] notifystart ret=%d errcode=%d errmsg=%s", resp.Ret, resp.ErrCode, resp.ErrMsg)
	}
	startCancel()

	// Start 5-minute getconfig keepalive heartbeat
	go h.runHeartbeat(ctx, baseURL, creds.BotToken)

	consecutiveErrors := 0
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
			// Long-poll timeout is normal; continue immediately
			if errors.Is(err, context.DeadlineExceeded) {
				continue
			}
			consecutiveErrors++
			backoff := time.Duration(minInt(consecutiveErrors*2, 30)) * time.Second
			log.Printf("[upstream] getupdates error (%d): %v; retry in %s", consecutiveErrors, err, backoff)
			select {
			case <-time.After(backoff):
			case <-ctx.Done():
				return
			}
			continue
		}

		consecutiveErrors = 0
		if meta != nil {
			if meta.Ret == ilink.RetSessionExpired || meta.ErrCode == ilink.RetSessionExpired {
				h.handleSessionExpired("getupdates")
				return
			}
			if meta.LongPollingTimeoutMs >= 5000 && meta.LongPollingTimeoutMs <= 120000 {
				pollTimeout = time.Duration(meta.LongPollingTimeoutMs) * time.Millisecond
			}
			if meta.GetUpdatesBuf != "" && meta.GetUpdatesBuf != buf {
				_ = h.store.SetUpdatesBuf(meta.GetUpdatesBuf)
			}

			// Side-tap: capture latest context_token from ANY inbound user message (text, image, file, voice, etc.)
			refreshed := false
			for _, m := range meta.Msgs {
				if m.ContextToken != "" && (m.MessageType == ilink.MessageTypeUser || m.MessageType == 0) {
					if _, err := h.store.UpdateContextToken(m.FromUserID, m.ContextToken); err == nil {
						refreshed = true
					}
				}
			}
			if refreshed {
				h.dingtalk.ResetCooldown("context_expired")
				go h.flushPendingReplay()
			}

			// Forward unmodified raw JSON bytes to the active chat harness (if any)
			if len(meta.Msgs) > 0 {
				log.Printf("[upstream] getupdates received %d msg(s), context_token_refreshed=%v", len(meta.Msgs), refreshed)
				h.enqueueForChatHarness(raw)
			}
		}
	}
}

func (h *Hub) runHeartbeat(ctx context.Context, baseURL, token string) {
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			userID, ctxTok, _ := h.store.GetContextToken()
			hbCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
			resp, err := h.ilink.GetConfig(hbCtx, baseURL, token, userID, ctxTok)
			cancel()

			ok := err == nil && (resp == nil || resp.Ret == 0)
			h.stateMu.Lock()
			h.heartbeatOK = ok
			h.lastHeartbeatAt = time.Now().Unix()
			h.stateMu.Unlock()

			if resp != nil && (resp.Ret == ilink.RetSessionExpired || resp.ErrCode == ilink.RetSessionExpired) {
				h.handleSessionExpired("heartbeat")
				return
			}
			if err != nil {
				log.Printf("[upstream] heartbeat getconfig error: %v", err)
			} else if resp != nil && resp.Ret != 0 {
				log.Printf("[upstream] heartbeat getconfig ret=%d errcode=%d errmsg=%s", resp.Ret, resp.ErrCode, resp.ErrMsg)
			}
		}
	}
}

func (h *Hub) handleSessionExpired(source string) {
	h.stateMu.Lock()
	already := h.sessionExpired
	h.sessionExpired = true
	h.heartbeatOK = false
	h.stateMu.Unlock()

	if already {
		return
	}
	log.Printf("[upstream] session expired (ret=-14) detected by %s; poller paused", source)
	adminURL := ""
	if h.cfg.AdminHost != "" {
		adminURL = "https://" + h.cfg.AdminHost
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		body := fmt.Sprintf("### ⚠️ WxRelay 微信登录态已过期 (ret=-14)\n\n- **检测来源**：%s\n- **影响**：微信收发与推送已暂停熔断\n- **处理方式**：请打开管理页面重新扫码（无需重启容器，下游 Key 全部不变）", source)
		if adminURL != "" {
			body += fmt.Sprintf("\n- **管理入口**：[%s](%s)", adminURL, adminURL)
		}
		_, err := h.dingtalk.SendMarkdown(ctx, "session_expired", time.Hour, "WxRelay 微信登录态已过期", body)
		if err != nil {
			log.Printf("[dingtalk] notify session_expired failed: %v", err)
		}
	}()
}

func (h *Hub) enqueueForChatHarness(raw []byte) {
	h.chatMu.Lock()
	online := h.chatOnline
	h.chatMu.Unlock()
	if !online {
		return
	}
	cp := make([]byte, len(raw))
	copy(cp, raw)
	select {
	case h.chatQueue <- cp:
	default:
		// Drop oldest when chat harness is unresponsive to avoid unbounded memory
		select {
		case <-h.chatQueue:
		default:
		}
		select {
		case h.chatQueue <- cp:
		default:
		}
	}
}

// WaitForChatUpdates implements single-active-poller takeover with epoch tracking and anti-ping-pong conflict alert.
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
		// Clear conflict banner once steady
		if len(h.conflictTimes) > 0 && time.Since(h.conflictTimes[len(h.conflictTimes)-1]) > 60*time.Second {
			h.pollerConflict = false
		}
	}
	h.chatMu.Unlock()

	if conflictTriggered {
		go h.notifyPollerConflict(conflictPeersSnapshot)
		// Mild anti-ping-pong cooldown when thrashing
		select {
		case <-time.After(3 * time.Second):
		case <-myCtx.Done():
			return nil, ErrPollerReplaced
		}
	}

	defer func() {
		h.chatMu.Lock()
		if h.chatEpoch == myEpoch {
			h.chatActiveCancel = nil
			h.chatOnline = false
		}
		h.chatMu.Unlock()
	}()

	if waitTimeout <= 0 {
		waitTimeout = 30 * time.Second
	}
	timer := time.NewTimer(waitTimeout)
	defer timer.Stop()

	select {
	case raw := <-h.chatQueue:
		return raw, nil
	case <-timer.C:
		buf := h.store.GetUpdatesBuf()
		return []byte(fmt.Sprintf(`{"ret":0,"msgs":[],"get_updates_buf":%q}`, buf)), nil
	case <-myCtx.Done():
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, ErrPollerReplaced
	}
}

func (h *Hub) notifyPollerConflict(peers []string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	body := fmt.Sprintf("### ⚠️ WxRelay 检测到主聊天双开冲突\n\n- **60 秒内多次抢占** `/ilink/bot/getupdates`\n- **来源地址**：`%v`\n- **建议**：请检查是否同时运行了两个主聊天 Harness（如未关闭小龙虾又启动了 dsh）", peers)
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
				case <-h.rootCtx.Done():
					job.respCh <- sendJobResult{err: h.rootCtx.Err()}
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

		if job.rawBody != nil {
			status, ct, body, err := h.ilink.RawPost(job.ctx, baseURL, "/ilink/bot/sendmessage", creds.BotToken, job.rawBody)
			lastSent = time.Now()
			job.respCh <- sendJobResult{status: status, contentType: ct, rawBody: body, err: err}
			return
		}

		resp, body, err := h.ilink.SendMessage(job.ctx, baseURL, creds.BotToken, *job.msg)
		lastSent = time.Now()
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
		case <-h.rootCtx.Done():
			// Drain remaining jobs best-effort before exit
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

func (h *Hub) ProxySendMessageRaw(ctx context.Context, rawBody []byte) (int, string, []byte, error) {
	if _, ok := h.store.GetCredentials(); !ok {
		return 0, "", nil, ErrNotLoggedIn
	}
	resCh := make(chan sendJobResult, 1)
	job := sendJob{ctx: ctx, rawBody: rawBody, respCh: resCh}
	select {
	case h.highPriCh <- job:
		h.queueDepth.Add(1)
	default:
		return 0, "", nil, ErrSendQueueFull
	}
	select {
	case res := <-resCh:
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
	return h.ilink.RawPost(ctx, h.upstreamBaseURL(creds), path, creds.BotToken, rawBody)
}

// PushItems sends text or media items via the shared queue, handling ret=-2 pending replay & DingTalk notifications.
func (h *Hub) PushItems(ctx context.Context, source, summary, toUserID string, items []ilink.MessageItem) PushOutcome {
	if _, ok := h.store.GetCredentials(); !ok {
		return PushOutcome{OK: false, Code: "NOT_LOGGED_IN", Message: ErrNotLoggedIn.Error()}
	}
	if h.IsSessionExpired() {
		return PushOutcome{OK: false, Code: "SESSION_EXPIRED", Message: ErrSessionExpired.Error(), WeixinRet: ilink.RetSessionExpired}
	}

	cachedUser, ctxToken, updatedAt := h.store.GetContextToken()
	if toUserID == "" {
		toUserID = cachedUser
	}
	ageSec := int64(0)
	if updatedAt > 0 {
		ageSec = time.Now().Unix() - updatedAt
	}
	if toUserID == "" || ctxToken == "" {
		queued := h.maybeQueuePending(source, summary, toUserID, items)
		h.notifyContextExpired(source, summary, queued, -2, ageSec)
		return PushOutcome{
			OK:           false,
			QueuedReplay: queued,
			Code:         "NO_CONTEXT_TOKEN",
			Message:      ErrNoContextToken.Error(),
			TokenAgeSec:  ageSec,
		}
	}

	msg := ilink.WeixinMessage{
		FromUserID:   "",
		ToUserID:     toUserID,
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
		return PushOutcome{OK: false, Code: "QUEUE_FULL", Message: ErrSendQueueFull.Error()}
	}

	var res sendJobResult
	select {
	case res = <-resCh:
	case <-ctx.Done():
		return PushOutcome{OK: false, Code: "CANCELED", Message: ctx.Err().Error()}
	}

	if res.err != nil {
		return PushOutcome{OK: false, Code: "UPSTREAM_ERROR", Message: res.err.Error(), TokenAgeSec: ageSec}
	}
	ret := 0
	if res.baseResp != nil {
		ret = res.baseResp.Ret
	}
	if ret == 0 {
		return PushOutcome{OK: true, TokenAgeSec: ageSec}
	}
	if ret == ilink.RetSessionExpired {
		h.handleSessionExpired("push")
		return PushOutcome{OK: false, Code: "SESSION_EXPIRED", Message: ErrSessionExpired.Error(), WeixinRet: ret, TokenAgeSec: ageSec}
	}

	// Typically ret=-2 (context_token expired or rate-limited)
	queued := h.maybeQueuePending(source, summary, toUserID, items)
	h.notifyContextExpired(source, summary, queued, ret, ageSec)
	return PushOutcome{
		OK:           false,
		QueuedReplay: queued,
		Code:         "CONTEXT_TOKEN_EXPIRED",
		Message:      fmt.Sprintf("wechat sendmessage failed (ret=%d), send any message to ClawBot on WeChat to refresh", ret),
		WeixinRet:    ret,
		TokenAgeSec:  ageSec,
	}
}

func (h *Hub) maybeQueuePending(source, summary, toUserID string, items []ilink.MessageItem) bool {
	if !h.store.PendingReplayEnabled(h.cfg.PendingReplayEnabled) {
		return false
	}
	h.pendingMu.Lock()
	defer h.pendingMu.Unlock()
	h.prunePendingLocked()
	if len(h.pendingItems) >= h.cfg.PendingReplayMaxItems {
		h.pendingItems = h.pendingItems[1:]
	}
	id, _ := ilink.RandomHex(6)
	h.pendingItems = append(h.pendingItems, PendingItem{
		ID:        id,
		Source:    source,
		Summary:   summary,
		ToUserID:  toUserID,
		Items:     items,
		CreatedAt: time.Now().Unix(),
	})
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

func (h *Hub) flushPendingReplay() {
	if !h.replaying.CompareAndSwap(false, true) {
		return
	}
	defer h.replaying.Store(false)

	h.pendingMu.Lock()
	h.prunePendingLocked()
	if len(h.pendingItems) == 0 {
		h.pendingMu.Unlock()
		return
	}
	batch := make([]PendingItem, len(h.pendingItems))
	copy(batch, h.pendingItems)
	h.pendingItems = nil
	h.pendingMu.Unlock()

	var failed []PendingItem
	for _, item := range batch {
		ctx, cancel := context.WithTimeout(h.rootCtx, 20*time.Second)
		out := h.PushItems(ctx, item.Source, item.Summary, item.ToUserID, item.Items)
		cancel()
		if !out.OK {
			failed = append(failed, item)
		}
	}
	if len(failed) > 0 {
		h.pendingMu.Lock()
		h.pendingItems = append(failed, h.pendingItems...)
		h.pendingMu.Unlock()
	}
}

func (h *Hub) notifyContextExpired(source, summary string, queued bool, ret int, ageSec int64) {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		status := "未暂存（调用方需重试）"
		if queued {
			status = "已暂存在内存，微信回复任意 1 个字后将自动补发"
		}
		ageStr := "未知"
		if ageSec > 0 {
			ageStr = fmt.Sprintf("%.1f 小时", float64(ageSec)/3600.0)
		}
		body := fmt.Sprintf(
			"### ⏳ WxRelay 微信推送通道休眠 (ret=%d)\n\n- **触发来源**：`%s`\n- **待发内容**：%s\n- **距上次微信互动**：%s\n- **暂存状态**：%s\n- **操作**：打开手机微信向 **微信ClawBot** 发送任意内容（如 `1`）即可刷新",
			ret, source, summary, ageStr, status,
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
	if req.ToUserID == "" {
		uid, _, _ := h.store.GetContextToken()
		req.ToUserID = uid
	}
	if req.ToUserID == "" {
		return nil, "", ErrNoContextToken
	}
	resp, err := h.ilink.GetUploadURL(ctx, h.upstreamBaseURL(creds), creds.BotToken, req)
	if err != nil {
		return nil, "", err
	}
	if resp.Ret == ilink.RetSessionExpired {
		h.handleSessionExpired("presign")
		return nil, "", ErrSessionExpired
	}
	if resp.Ret != 0 {
		return nil, "", fmt.Errorf("getuploadurl ret=%d errmsg=%s", resp.Ret, resp.ErrMsg)
	}
	return resp, h.ilink.ResolveCDNUploadURL(resp, req.FileKey), nil
}

func (h *Hub) UploadAndPushFile(ctx context.Context, source, toUserID, filename, asType, caption string, data []byte) PushOutcome {
	creds, ok := h.store.GetCredentials()
	if !ok {
		return PushOutcome{OK: false, Code: "NOT_LOGGED_IN", Message: ErrNotLoggedIn.Error()}
	}
	if h.IsSessionExpired() {
		return PushOutcome{OK: false, Code: "SESSION_EXPIRED", Message: ErrSessionExpired.Error(), WeixinRet: ilink.RetSessionExpired}
	}
	cachedUser, _, _ := h.store.GetContextToken()
	if toUserID == "" {
		toUserID = cachedUser
	}
	if toUserID == "" {
		return PushOutcome{OK: false, Code: "NO_CONTEXT_TOKEN", Message: ErrNoContextToken.Error()}
	}

	mediaType := ilink.DetectUploadMediaType(filename, asType)
	upRes, err := h.ilink.UploadMedia(ctx, h.upstreamBaseURL(creds), creds.BotToken, toUserID, data, mediaType)
	if err != nil {
		return PushOutcome{OK: false, Code: "UPLOAD_FAILED", Message: err.Error()}
	}

	items := []ilink.MessageItem{ilink.BuildMediaItem(filename, mediaType, upRes)}
	out := h.PushItems(ctx, source, fmt.Sprintf("文件: %s (%d bytes)", filename, len(data)), toUserID, items)
	if out.OK && caption != "" {
		_ = h.PushItems(ctx, source, "附言", toUserID, []ilink.MessageItem{
			{Type: ilink.ItemTypeText, TextItem: &ilink.TextItem{Text: caption}},
		})
	}
	return out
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
	h.stopUpstreamPoller(true)
	if err := h.store.ClearCredentials(); err != nil {
		return err
	}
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
	uid, ctxTok, updatedAt := h.store.GetContextToken()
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
	chatOnline := h.chatOnline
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
		OwnerUserID:          uid,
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

package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/hughcube/wxrelay/internal/ilink"
)

type ControlCommandConfig struct {
	Enabled bool   `json:"enabled"`
	Prefix  string `json:"prefix"`
}

type parsedControlCmd struct {
	Command      string
	FromUserID   string
	ContextToken string
	PendingCount int
}

func (h *Hub) ControlCommandConfig() ControlCommandConfig {
	enabled, prefix := h.store.ControlCommandConfig(h.cfg.ControlCommandEnabled, h.cfg.ControlCommandPrefix)
	return ControlCommandConfig{Enabled: enabled, Prefix: prefix}
}

func (h *Hub) SetControlCommandConfig(enabled bool, prefix string) (ControlCommandConfig, error) {
	cleaned, err := h.store.SetControlCommandConfig(enabled, prefix)
	if err != nil {
		return ControlCommandConfig{}, err
	}
	return ControlCommandConfig{Enabled: enabled, Prefix: cleaned}, nil
}

func escapeForm(prefix string) string {
	if prefix == "" {
		return ""
	}
	r, _ := utf8.DecodeRuneInString(prefix)
	if r == utf8.RuneError {
		return ""
	}
	return string(r) + prefix
}

// matchControlCommand strictly matches single-line pure-text built-in commands under
// the dedicated namespace prefix (e.g. /wxr, /wxr ping|status|replay|help, plus /wxrelay alias).
// Also supports doubled-first-rune escape (e.g. //wxr ping -> forwards "/wxr ping" to LLM).
func matchControlCommand(text, prefix string) (cmd string, escapedText string, matched bool, escaped bool) {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" || strings.ContainsAny(trimmed, "\r\n") {
		return "", "", false, false
	}

	// 1. Check escape pass-through first (e.g. //wxr ... or ##wxr ... or ！！wxr ... or //wxrelay ...)
	escCandidates := []string{escapeForm(prefix)}
	if !strings.EqualFold(prefix, "/wxrelay") {
		escCandidates = append(escCandidates, "//wxrelay")
	}
	lowerTrimmed := strings.ToLower(trimmed)
	for _, esc := range escCandidates {
		if esc == "" {
			continue
		}
		lowerEsc := strings.ToLower(esc)
		if lowerTrimmed == lowerEsc || strings.HasPrefix(lowerTrimmed, lowerEsc+" ") || strings.HasPrefix(lowerTrimmed, lowerEsc+"\t") {
			_, firstSize := utf8.DecodeRuneInString(trimmed)
			return "", trimmed[firstSize:], false, true
		}
	}

	// 2. Match namespace prefix + optional registered subcommand only
	fields := strings.Fields(trimmed)
	if len(fields) == 0 || len(fields) > 2 {
		return "", "", false, false
	}
	head := strings.ToLower(fields[0])
	if head != strings.ToLower(prefix) && head != "/wxrelay" {
		return "", "", false, false
	}
	if len(fields) == 1 {
		return "ping", "", true, false
	}
	switch strings.ToLower(fields[1]) {
	case "ping", "status", "replay", "help":
		return strings.ToLower(fields[1]), "", true, false
	default:
		// Unknown subcommand or natural language sentence (e.g. "/wxr 怎么配"): pass through untouched
		return "", "", false, false
	}
}

type inboundMsgInspect struct {
	FromUserID   string `json:"from_user_id"`
	MessageType  int    `json:"message_type"`
	ContextToken string `json:"context_token"`
	ItemList     []struct {
		Type     int             `json:"type"`
		RefMsg   json.RawMessage `json:"ref_msg"`
		TextItem *struct {
			Text string `json:"text"`
		} `json:"text_item"`
	} `json:"item_list"`
}

func isNullOrEmptyJSON(raw json.RawMessage) bool {
	b := bytes.TrimSpace(raw)
	return len(b) == 0 || bytes.Equal(b, []byte("null"))
}

func rewriteEscapedMsgJSON(rawMsg json.RawMessage, newText string) (json.RawMessage, bool) {
	var m map[string]any
	if err := decodeJSONUseNumber(rawMsg, &m); err != nil {
		return rawMsg, false
	}
	items, ok := m["item_list"].([]any)
	if !ok || len(items) != 1 {
		return rawMsg, false
	}
	first, ok := items[0].(map[string]any)
	if !ok {
		return rawMsg, false
	}
	ti, ok := first["text_item"].(map[string]any)
	if !ok {
		return rawMsg, false
	}
	ti["text"] = newText
	out, err := marshalNoEscapeHTML(m)
	if err != nil {
		return rawMsg, false
	}
	return json.RawMessage(out), true
}

// filterControlCommands inspects a raw getupdates payload at the per-message level.
// - If 0 messages match or escape, returns the exact unmodified raw bytes (zero-copy lossless).
// - If all messages are control commands, returns nil (LLM harness is never notified).
// - If mixed, strips only control commands and forwards remaining messages verbatim.
func (h *Hub) filterControlCommands(raw []byte) (forwardRaw []byte, cmds []parsedControlCmd, activePrefix string) {
	cfg := h.ControlCommandConfig()
	if !cfg.Enabled {
		return raw, nil, cfg.Prefix
	}

	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		return raw, nil, cfg.Prefix
	}
	msgsRaw, hasMsgs := top["msgs"]
	if !hasMsgs || len(msgsRaw) == 0 {
		return raw, nil, cfg.Prefix
	}
	var rawMsgs []json.RawMessage
	if err := json.Unmarshal(msgsRaw, &rawMsgs); err != nil || len(rawMsgs) == 0 {
		return raw, nil, cfg.Prefix
	}

	ownerUID := h.store.OwnerUserID()
	pendingCnt := h.pendingCountSnapshot()

	kept := make([]json.RawMessage, 0, len(rawMsgs))
	modified := false

	for _, rm := range rawMsgs {
		var ins inboundMsgInspect
		if err := json.Unmarshal(rm, &ins); err != nil {
			kept = append(kept, rm)
			continue
		}
		// Strictly guard: owner only, user message only, pure single text item without quote-reply ref_msg
		isUserMsg := ins.MessageType == ilink.MessageTypeUser || ins.MessageType == 0
		isOwner := ins.FromUserID != "" && (ownerUID == "" || ins.FromUserID == ownerUID)
		isPureText := len(ins.ItemList) == 1 &&
			ins.ItemList[0].Type == ilink.ItemTypeText &&
			ins.ItemList[0].TextItem != nil &&
			isNullOrEmptyJSON(ins.ItemList[0].RefMsg)

		if !isUserMsg || !isOwner || !isPureText {
			kept = append(kept, rm)
			continue
		}

		cmd, escapedText, matched, escaped := matchControlCommand(ins.ItemList[0].TextItem.Text, cfg.Prefix)
		if matched {
			modified = true
			cmds = append(cmds, parsedControlCmd{
				Command:      cmd,
				FromUserID:   ins.FromUserID,
				ContextToken: ins.ContextToken,
				PendingCount: pendingCnt,
			})
			continue
		}
		if escaped {
			if rewritten, ok := rewriteEscapedMsgJSON(rm, escapedText); ok {
				modified = true
				kept = append(kept, rewritten)
				continue
			}
		}
		kept = append(kept, rm)
	}

	if !modified {
		return raw, nil, cfg.Prefix
	}
	if len(kept) == 0 {
		return nil, cmds, cfg.Prefix
	}

	rebuiltMsgs, err := marshalNoEscapeHTML(kept)
	if err != nil {
		return raw, cmds, cfg.Prefix
	}
	top["msgs"] = json.RawMessage(rebuiltMsgs)
	rebuiltTop, err := marshalNoEscapeHTML(top)
	if err != nil {
		return raw, cmds, cfg.Prefix
	}
	return rebuiltTop, cmds, cfg.Prefix
}

func (h *Hub) pendingCountSnapshot() int {
	h.pendingMu.Lock()
	h.prunePendingLocked()
	cnt := len(h.pendingItems)
	h.pendingMu.Unlock()
	return cnt
}

func (h *Hub) executeControlCommand(c parsedControlCmd, prefix string) {
	replyText := h.buildControlReply(c, prefix)
	if replyText == "" {
		return
	}
	ctx, cancel := context.WithTimeout(h.rootCtx, 20*time.Second)
	defer cancel()
	if err := h.sendControlReply(ctx, c.FromUserID, c.ContextToken, replyText); err != nil {
		log.Printf("[control] reply cmd=%q failed: %v", c.Command, err)
	} else {
		log.Printf("[control] handled cmd=%q prefix=%q (bypassed chat harness)", c.Command, prefix)
	}
}

func (h *Hub) buildControlReply(c parsedControlCmd, prefix string) string {
	st := h.Status()
	chatLabel := "离线（代理保活中）"
	if st.PollerConflict {
		chatLabel = "双开冲突"
	} else if st.ChatHarnessOnline {
		chatLabel = "在线"
	}

	switch c.Command {
	case "ping":
		if c.PendingCount > 0 {
			return fmt.Sprintf("pong ✅\n主聊天：%s | Token：已刷新\n正在自动补发 %d 条暂存消息...", chatLabel, c.PendingCount)
		}
		return fmt.Sprintf("pong ✅\n主聊天：%s | 暂存：0 | Token：已刷新", chatLabel)

	case "status":
		hbLabel := "正常"
		if !st.HeartbeatOK {
			hbLabel = "异常"
		}
		hbAge := "刚刚"
		if st.LastHeartbeatAt > 0 {
			hbAge = formatDurationZH(time.Since(time.Unix(st.LastHeartbeatAt, 0))) + "前"
		}
		uptime := formatDurationZH(time.Since(h.startedAt))
		return fmt.Sprintf(
			"WxRelay 运行状态 ✅\n- 微信账号：%s\n- 上游轮询：%s（%s）\n- 主聊天 Harness：%s\n- Context Token：已刷新（刚刚）\n- 加密暂存队列：%d 条\n- 服务运行时长：%s",
			st.BotID, hbLabel, hbAge, chatLabel, st.PendingReplayCount, uptime,
		)

	case "replay":
		before := h.pendingCountSnapshot()
		if before == 0 {
			return "当前无暂存待补发消息 ✅"
		}
		sent, after, alreadyRunning := h.flushPendingReplaySync()
		if alreadyRunning {
			return fmt.Sprintf("后台正在执行暂存补发（当前剩余 %d 条），请稍后发送 %s status 查看结果", after, prefix)
		}
		if after == 0 {
			return fmt.Sprintf("暂存补发完成 ✅（已补发 %d 条，剩余 0 条）", sent)
		}
		return fmt.Sprintf("暂存补发已执行：已发送 %d 条，剩余 %d 条待重试", sent, after)

	case "help":
		esc := escapeForm(prefix)
		return fmt.Sprintf(
			"WxRelay 本机控制指令（不转发大模型）\n- %s 或 %s ping：探活、静默续期 Token 并触发补发\n- %s status：查看完整运行状态\n- %s replay：手动立即补发暂存队列\n- %s help：查看此帮助\n- 逃逸透传：发 %s ... 将去掉首字符后原样转给大模型",
			prefix, prefix, prefix, prefix, prefix, esc,
		)

	default:
		return ""
	}
}

func (h *Hub) sendControlReply(ctx context.Context, toUserID, ctxToken, text string) error {
	if _, ok := h.store.GetCredentials(); !ok {
		return ErrNotLoggedIn
	}
	if ctxToken == "" {
		_, tok, _ := h.store.GetContextTokenForUser(toUserID)
		ctxToken = tok
	}
	if toUserID == "" || ctxToken == "" {
		return ErrNoContextToken
	}

	msg := ilink.WeixinMessage{
		FromUserID:   "",
		ToUserID:     toUserID,
		ClientID:     ilink.NewClientID(),
		MessageType:  ilink.MessageTypeBot,
		MessageState: ilink.MessageStateFinish,
		ItemList: []ilink.MessageItem{{
			Type:     ilink.ItemTypeText,
			TextItem: &ilink.TextItem{Text: text},
		}},
		ContextToken: ctxToken,
	}

	resCh := make(chan sendJobResult, 1)
	select {
	case h.highPriCh <- sendJob{ctx: ctx, msg: &msg, respCh: resCh}:
		h.queueDepth.Add(1)
	default:
		return ErrSendQueueFull
	}

	select {
	case res := <-resCh:
		if res.err != nil {
			return res.err
		}
		if res.baseResp.IsSessionExpired() {
			h.handleSessionExpired("control_reply", 0)
			return ErrSessionExpired
		}
		if !res.baseResp.IsOK() {
			return fmt.Errorf("control reply ret=%d errcode=%d errmsg=%s", res.baseResp.Ret, res.baseResp.ErrCode, res.baseResp.ErrMsg)
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func formatDurationZH(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	sec := int64(d.Seconds())
	if sec < 60 {
		return fmt.Sprintf("%d 秒", sec)
	}
	if sec < 3600 {
		return fmt.Sprintf("%d 分钟", sec/60)
	}
	h := sec / 3600
	m := (sec % 3600) / 60
	if m == 0 {
		return fmt.Sprintf("%d 小时", h)
	}
	return fmt.Sprintf("%d 小时 %d 分", h, m)
}

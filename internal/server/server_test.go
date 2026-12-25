package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hughcube/wxrelay/internal/config"
	"github.com/hughcube/wxrelay/internal/ilink"
	"github.com/hughcube/wxrelay/internal/notify"
	"github.com/hughcube/wxrelay/internal/relay"
	"github.com/hughcube/wxrelay/internal/store"
)

func setupTestEnv(t *testing.T, upstreamHandler http.HandlerFunc) (*Server, *relay.Hub, string, string, string, func()) {
	t.Helper()

	upstream := httptest.NewServer(upstreamHandler)
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.Header().Set("x-encrypted-param", "enc_param_from_mock_cdn")
		w.WriteHeader(http.StatusOK)
	}))

	cfg := config.Config{
		APIHost:               "api.wxrelay.test",
		AdminHost:             "gui.wxrelay.test",
		DataDir:               t.TempDir(),
		MasterKey:             "unit-test-master-key",
		AdminRequireMTLS:      true,
		ILinkBaseURL:          upstream.URL,
		SendMinInterval:       0,
		MaxUploadBytes:        10 << 20,
		PendingReplayEnabled:  true,
		PendingReplayTTL:      time.Hour,
		PendingReplayMaxItems: 10,
		ControlCommandEnabled: true,
		ControlCommandPrefix:  "/wxr",
	}

	st, err := store.Open(cfg.DataDir, cfg.MasterKey)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	chatKey, _, err := st.EnsureChatKey()
	if err != nil {
		t.Fatalf("ensure chat key: %v", err)
	}
	_, pushKey, err := st.CreatePushKey("test-agent")
	if err != nil {
		t.Fatalf("create push key: %v", err)
	}
	if err := st.SaveCredentials(store.Credentials{
		BotToken: "native_secret_bot_token",
		BaseURL:  upstream.URL,
		BotID:    "bot_test",
		UserID:   "owner@im.wechat",
	}); err != nil {
		t.Fatalf("save creds: %v", err)
	}

	cli := ilink.NewClientWithHTTP(upstream.Client(), cdn.URL)
	dt := notify.NewDingTalk(false, "", "")
	hub := relay.NewHub(cfg, st, cli, dt)
	hub.Start()
	srv := New(cfg, hub)

	cleanup := func() {
		hub.Stop(2 * time.Second)
		upstream.Close()
		cdn.Close()
	}
	return srv, hub, chatKey, pushKey, st.PushPathPrefix(), cleanup
}

func TestSinglePortHostAndMTLSZeroBypass(t *testing.T) {
	srv, _, chatKey, pushKey, pushPrefix, cleanup := setupTestEnv(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "getupdates") {
			time.Sleep(100 * time.Millisecond)
			_, _ = w.Write([]byte(`{"ret":0,"msgs":[]}`))
			return
		}
		_, _ = w.Write([]byte(`{"ret":0}`))
	})
	defer cleanup()

	// 1. Public API host must NEVER reach admin routes -> 404
	req := httptest.NewRequest(http.MethodGet, "http://api.wxrelay.test/api/overview", nil)
	req.Host = "api.wxrelay.test"
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("public API host reached admin path: status=%d", rec.Code)
	}

	// 2. Domain fronting / forged Host=ADMIN_HOST without mTLS SUCCESS header -> 403
	req2 := httptest.NewRequest(http.MethodGet, "http://gui.wxrelay.test/api/overview", nil)
	req2.Host = "gui.wxrelay.test"
	rec2 := httptest.NewRecorder()
	srv.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusForbidden {
		t.Fatalf("admin host without mTLS header should be 403, got %d", rec2.Code)
	}

	// 3. Valid mTLS SUCCESS header on ADMIN_HOST -> 200
	req3 := httptest.NewRequest(http.MethodGet, "http://gui.wxrelay.test/api/overview", nil)
	req3.Host = "gui.wxrelay.test"
	req3.Header.Set("X-SSL-Client-Verify", "SUCCESS")
	req3.Header.Set("X-SSL-Client-DN", "CN=alice,OU=sites:*")
	rec3 := httptest.NewRecorder()
	srv.ServeHTTP(rec3, req3)
	if rec3.Code != http.StatusOK {
		t.Fatalf("admin host with valid mTLS should be 200, got %d body=%s", rec3.Code, rec3.Body.String())
	}

	// 4. Key isolation: PUSH_KEY cannot call /ilink/bot/*, CHAT_KEY cannot call /<pushPrefix>/*
	req4 := httptest.NewRequest(http.MethodPost, "http://api.wxrelay.test/ilink/bot/sendmessage", strings.NewReader(`{}`))
	req4.Host = "api.wxrelay.test"
	req4.Header.Set("Authorization", "Bearer "+pushKey)
	rec4 := httptest.NewRecorder()
	srv.ServeHTTP(rec4, req4)
	if rec4.Code != http.StatusUnauthorized {
		t.Fatalf("push_key must be rejected on /ilink/bot/*, got %d", rec4.Code)
	}

	req5 := httptest.NewRequest(http.MethodGet, "http://api.wxrelay.test/"+pushPrefix+"/status", nil)
	req5.Host = "api.wxrelay.test"
	req5.Header.Set("Authorization", "Bearer "+chatKey)
	rec5 := httptest.NewRecorder()
	srv.ServeHTTP(rec5, req5)
	if rec5.Code != http.StatusUnauthorized {
		t.Fatalf("chat_key must be rejected on push endpoints, got %d", rec5.Code)
	}

	// 5. Unknown host -> 404
	req6 := httptest.NewRequest(http.MethodGet, "http://evil.example.com/", nil)
	req6.Host = "evil.example.com"
	rec6 := httptest.NewRecorder()
	srv.ServeHTTP(rec6, req6)
	if rec6.Code != http.StatusNotFound {
		t.Fatalf("unknown host should be 404, got %d", rec6.Code)
	}
}

func TestLosslessPassthroughAndPushFileAndReplay(t *testing.T) {
	var (
		mu              sync.Mutex
		lastSendRawBody string
		lastAuthHeader  string
		sendCallCount   atomic.Int32
		emitInbound     = make(chan string, 1)
		failNextSend    atomic.Bool
		notifyStopHits  atomic.Int32
	)

	srv, hub, chatKey, pushKey, pushPrefix, cleanup := setupTestEnv(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ilink/bot/getupdates":
			select {
			case ctxTok := <-emitInbound:
				_, _ = w.Write([]byte(`{"ret":0,"get_updates_buf":"buf2","msgs":[{"from_user_id":"owner@im.wechat","message_type":1,"context_token":"` + ctxTok + `","item_list":[{"type":1,"text_item":{"text":"hi"}}]}]}`))
			case <-time.After(80 * time.Millisecond):
				_, _ = w.Write([]byte(`{"ret":0,"msgs":[]}`))
			}
		case "/ilink/bot/sendmessage":
			body, _ := io.ReadAll(r.Body)
			mu.Lock()
			lastSendRawBody = string(body)
			lastAuthHeader = r.Header.Get("Authorization")
			mu.Unlock()
			sendCallCount.Add(1)
			if failNextSend.Swap(false) {
				_, _ = w.Write([]byte(`{"ret":-2,"errmsg":"context_token expired"}`))
				return
			}
			_, _ = w.Write([]byte(`{"ret":0}`))
		case "/ilink/bot/getuploadurl":
			_, _ = w.Write([]byte(`{"ret":0,"upload_param":"mock_up_param"}`))
		case "/ilink/bot/msg/notifystop":
			notifyStopHits.Add(1)
			_, _ = w.Write([]byte(`{"ret":0}`))
		default:
			_, _ = w.Write([]byte(`{"ret":0}`))
		}
	})
	defer cleanup()

	// 1. Transparent sendmessage preserves arbitrary future/nested fields untouched & swaps token to native bot_token
	payloadWithUnknownField := `{"base_info":{"channel_version":"2.1.10"},"msg":{"to_user_id":"owner@im.wechat","context_token":"ct_client","item_list":[{"type":4,"file_item":{"media":{"encrypt_query_param":"ep1","aes_key":"ak1","encrypt_type":1},"file_name":"a.pdf","future_field":"must_survive"}}]}}`
	req := httptest.NewRequest(http.MethodPost, "http://api.wxrelay.test/ilink/bot/sendmessage", strings.NewReader(payloadWithUnknownField))
	req.Host = "api.wxrelay.test"
	req.Header.Set("Authorization", "Bearer "+chatKey)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("passthrough sendmessage failed: %d %s", rec.Code, rec.Body.String())
	}
	mu.Lock()
	gotBody, gotAuth := lastSendRawBody, lastAuthHeader
	mu.Unlock()
	if gotBody != payloadWithUnknownField {
		t.Fatalf("body modified during passthrough!\ngot:  %s\nwant: %s", gotBody, payloadWithUnknownField)
	}
	if gotAuth != "Bearer native_secret_bot_token" {
		t.Fatalf("upstream auth header was not swapped to native bot_token: %q", gotAuth)
	}

	// 2. Main chat harness calling notifystop must be swallowed (must not kill proxy upstream liveness)
	nsReq := httptest.NewRequest(http.MethodPost, "http://api.wxrelay.test/ilink/bot/msg/notifystop", strings.NewReader(`{}`))
	nsReq.Host = "api.wxrelay.test"
	nsReq.Header.Set("Authorization", "Bearer "+chatKey)
	nsRec := httptest.NewRecorder()
	srv.ServeHTTP(nsRec, nsReq)
	if nsRec.Code != http.StatusOK || notifyStopHits.Load() != 0 {
		t.Fatalf("notifystop should be swallowed, code=%d upstreamHits=%d", nsRec.Code, notifyStopHits.Load())
	}

	// 3. Seed context_token via inbound message, then push a file via server multipart
	emitInbound <- "ctx_token_initial"
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, tok, _ := hub.Store().GetContextToken(); tok == "ctx_token_initial" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	var mbuf bytes.Buffer
	mw := multipart.NewWriter(&mbuf)
	fw, _ := mw.CreateFormFile("file", "report.pdf")
	_, _ = fw.Write([]byte("%PDF-1.7 dummy content"))
	_ = mw.Close()

	fReq := httptest.NewRequest(http.MethodPost, "http://api.wxrelay.test/"+pushPrefix+"/file", &mbuf)
	fReq.Host = "api.wxrelay.test"
	fReq.Header.Set("Authorization", "Bearer "+pushKey)
	fReq.Header.Set("Content-Type", mw.FormDataContentType())
	fRec := httptest.NewRecorder()
	srv.ServeHTTP(fRec, fReq)
	if fRec.Code != http.StatusOK {
		t.Fatalf("push file failed: %d %s", fRec.Code, fRec.Body.String())
	}
	mu.Lock()
	fileSendBody := lastSendRawBody
	mu.Unlock()
	if !strings.Contains(fileSendBody, `"file_name":"report.pdf"`) || !strings.Contains(fileSendBody, `"encrypt_query_param":"enc_param_from_mock_cdn"`) {
		t.Fatalf("unexpected file sendmessage body: %s", fileSendBody)
	}

	// 4. Simulate ret=-2 -> queued in memory -> inbound refresh triggers automatic replay
	failNextSend.Store(true)
	tReq := httptest.NewRequest(http.MethodPost, "http://api.wxrelay.test/"+pushPrefix+"/text", strings.NewReader(`{"text":"replay me"}`))
	tReq.Host = "api.wxrelay.test"
	tReq.Header.Set("Authorization", "Bearer "+pushKey)
	tRec := httptest.NewRecorder()
	srv.ServeHTTP(tRec, tReq)
	if tRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 on ret=-2, got %d %s", tRec.Code, tRec.Body.String())
	}
	var out relay.PushOutcome
	_ = json.Unmarshal(tRec.Body.Bytes(), &out)
	if !out.QueuedReplay || out.Code != "CONTEXT_TOKEN_EXPIRED" {
		t.Fatalf("expected queued_replay=true & CONTEXT_TOKEN_EXPIRED, got %+v", out)
	}

	beforeReplay := sendCallCount.Load()
	emitInbound <- "ctx_token_refreshed"

	replayDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(replayDeadline) {
		if sendCallCount.Load() > beforeReplay {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if sendCallCount.Load() <= beforeReplay {
		t.Fatal("pending replay did not fire after context_token refresh")
	}
	mu.Lock()
	replayedBody := lastSendRawBody
	mu.Unlock()
	if !strings.Contains(replayedBody, `"text":"replay me"`) || !strings.Contains(replayedBody, `"context_token":"ctx_token_refreshed"`) {
		t.Fatalf("replayed body mismatch: %s", replayedBody)
	}
}

func TestSingleActivePollerTakeoverAndPresignDirectCDN(t *testing.T) {
	srv, hub, chatKey, pushKey, pushPrefix, cleanup := setupTestEnv(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ilink/bot/getupdates":
			time.Sleep(100 * time.Millisecond)
			_, _ = w.Write([]byte(`{"ret":0,"msgs":[]}`))
		case "/ilink/bot/getuploadurl":
			_, _ = w.Write([]byte(`{"ret":0,"upload_full_url":"https://cdn.example/upload?encrypted_query_param=ep_direct"}`))
		case "/ilink/bot/sendmessage":
			_, _ = w.Write([]byte(`{"ret":0}`))
		default:
			_, _ = w.Write([]byte(`{"ret":0}`))
		}
	})
	defer cleanup()

	// 1. First chat poller connects, second immediately takes over -> first receives 409
	firstDone := make(chan int, 1)
	go func() {
		r1 := httptest.NewRequest(http.MethodPost, "http://api.wxrelay.test/ilink/bot/getupdates", strings.NewReader(`{}`))
		r1.Host = "api.wxrelay.test"
		r1.Header.Set("Authorization", "Bearer "+chatKey)
		w1 := httptest.NewRecorder()
		srv.ServeHTTP(w1, r1)
		firstDone <- w1.Code
	}()

	time.Sleep(40 * time.Millisecond)
	r2 := httptest.NewRequest(http.MethodPost, "http://api.wxrelay.test/ilink/bot/getupdates", strings.NewReader(`{}`))
	r2.Host = "api.wxrelay.test"
	r2.Header.Set("Authorization", "Bearer "+chatKey)
	go func() {
		w2 := httptest.NewRecorder()
		srv.ServeHTTP(w2, r2)
	}()

	select {
	case code := <-firstDone:
		if code != http.StatusConflict {
			t.Fatalf("expected first superseded poller to get 409, got %d", code)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for first poller to be superseded")
	}

	// 2. Direct CDN presign + media/send flow (zero file bandwidth on relay)
	_, _ = hub.Store().UpdateContextToken("owner@im.wechat", "ctx_direct_1")
	pReq := httptest.NewRequest(http.MethodPost, "http://api.wxrelay.test/"+pushPrefix+"/media/presign", strings.NewReader(`{"filekey":"fk1","media_type":3,"rawsize":10,"filesize":16,"rawfilemd5":"abc","aeskey":"00112233445566778899aabbccddeeff"}`))
	pReq.Host = "api.wxrelay.test"
	pReq.Header.Set("Authorization", "Bearer "+pushKey)
	pRec := httptest.NewRecorder()
	srv.ServeHTTP(pRec, pReq)
	if pRec.Code != http.StatusOK || !strings.Contains(pRec.Body.String(), `"upload_url":"https://cdn.example/upload?encrypted_query_param=ep_direct"`) {
		t.Fatalf("presign failed: code=%d body=%s", pRec.Code, pRec.Body.String())
	}

	sReq := httptest.NewRequest(http.MethodPost, "http://api.wxrelay.test/"+pushPrefix+"/media/send", strings.NewReader(`{"summary":"file.pdf","items":[{"type":4,"file_item":{"file_name":"file.pdf","len":"10","md5":"abc","media":{"encrypt_query_param":"ep_direct","aes_key":"YWJj","encrypt_type":1}}}]}`))
	sReq.Host = "api.wxrelay.test"
	sReq.Header.Set("Authorization", "Bearer "+pushKey)
	sRec := httptest.NewRecorder()
	srv.ServeHTTP(sRec, sReq)
	if sRec.Code != http.StatusOK || !strings.Contains(sRec.Body.String(), `"ok":true`) {
		t.Fatalf("media/send failed: code=%d body=%s", sRec.Code, sRec.Body.String())
	}
}

func TestReliabilityHardeningRegressions(t *testing.T) {
	var (
		mode           atomic.Int32 // 0=ok empty body, 1=errcode -2 (ret omitted), 2=errcode -14
		notifyStopHits atomic.Int32
		emitInbound    = make(chan string, 2)
	)

	srv, hub, chatKey, pushKey, pushPrefix, cleanup := setupTestEnv(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ilink/bot/getupdates":
			select {
			case raw := <-emitInbound:
				_, _ = w.Write([]byte(raw))
			case <-time.After(60 * time.Millisecond):
				_, _ = w.Write([]byte(`{"ret":0,"msgs":[]}`))
			}
		case "/ilink/bot/sendmessage":
			switch mode.Load() {
			case 0:
				// Empty HTTP 200 body must be treated as success (not 502 JSON parse error)
				w.WriteHeader(http.StatusOK)
			case 1:
				// errcode=-2 without ret field must fail & queue replay (never false-success 200)
				_, _ = w.Write([]byte(`{"errcode":-2,"errmsg":"context invalid"}`))
			case 2:
				_, _ = w.Write([]byte(`{"errcode":-14,"errmsg":"session expired"}`))
			}
		case "/ilink/bot/msg/notifystop":
			notifyStopHits.Add(1)
			_, _ = w.Write([]byte(`{"ret":0}`))
		default:
			_, _ = w.Write([]byte(`{"ret":0}`))
		}
	})

	// Seed owner context_token and verify a stranger message does NOT overwrite owner's token
	_, _ = hub.Store().UpdateContextToken("owner@im.wechat", "ctx_owner_1")
	_, _ = hub.Store().UpdateContextToken("stranger@im.wechat", "ctx_stranger_99")
	uid, tok, _ := hub.Store().GetContextToken()
	if uid != "owner@im.wechat" || tok != "ctx_owner_1" {
		t.Fatalf("stranger overwrote owner context_token: uid=%q tok=%q", uid, tok)
	}

	// 1. Empty 200 body on sendmessage -> OK
	mode.Store(0)
	reqOK := httptest.NewRequest(http.MethodPost, "http://api.wxrelay.test/"+pushPrefix+"/text", strings.NewReader(`{"text":"empty body ok"}`))
	reqOK.Host = "api.wxrelay.test"
	reqOK.Header.Set("Authorization", "Bearer "+pushKey)
	recOK := httptest.NewRecorder()
	srv.ServeHTTP(recOK, reqOK)
	if recOK.Code != http.StatusOK {
		t.Fatalf("empty 200 sendmessage body should succeed, got %d %s", recOK.Code, recOK.Body.String())
	}

	// 2. errcode=-2 with omitted ret -> 409 CONTEXT_TOKEN_EXPIRED & queued once
	mode.Store(1)
	reqFail := httptest.NewRequest(http.MethodPost, "http://api.wxrelay.test/"+pushPrefix+"/text", strings.NewReader(`{"text":"must not duplicate"}`))
	reqFail.Host = "api.wxrelay.test"
	reqFail.Header.Set("Authorization", "Bearer "+pushKey)
	recFail := httptest.NewRecorder()
	srv.ServeHTTP(recFail, reqFail)
	if recFail.Code != http.StatusConflict {
		t.Fatalf("errcode=-2 must return 409, got %d %s", recFail.Code, recFail.Body.String())
	}
	if cnt := hub.Status().PendingReplayCount; cnt != 1 {
		t.Fatalf("expected pending_replay_count=1, got %d", cnt)
	}

	// Trigger replay while upstream STILL returns errcode=-2 -> count MUST stay 1 (no 2x duplication!)
	emitInbound <- `{"ret":0,"get_updates_buf":"b2","msgs":[{"from_user_id":"owner@im.wechat","message_type":1,"context_token":"ctx_owner_2"}]}`
	time.Sleep(250 * time.Millisecond)
	if cnt := hub.Status().PendingReplayCount; cnt != 1 {
		t.Fatalf("failed replay duplicated pending queue! expected 1, got %d", cnt)
	}

	// 3. Inter-poll grace window: inbound message arriving right after getupdates returns is buffered, NOT dropped
	p1 := httptest.NewRequest(http.MethodPost, "http://api.wxrelay.test/ilink/bot/getupdates", strings.NewReader(`{}`))
	p1.Host = "api.wxrelay.test"
	p1.Header.Set("Authorization", "Bearer "+chatKey)
	p1Ctx, p1Cancel := context.WithTimeout(p1.Context(), 80*time.Millisecond)
	defer p1Cancel()
	w1 := httptest.NewRecorder()
	srv.ServeHTTP(w1, p1.WithContext(p1Ctx))

	// Now chat harness is between polls (grace window active); emit inbound message
	emitInbound <- `{"ret":0,"get_updates_buf":"b3","msgs":[{"from_user_id":"owner@im.wechat","message_type":1,"context_token":"ctx_owner_3","item_list":[{"type":1,"text_item":{"text":"between-polls"}}]}]}`
	time.Sleep(150 * time.Millisecond)

	p2 := httptest.NewRequest(http.MethodPost, "http://api.wxrelay.test/ilink/bot/getupdates", strings.NewReader(`{}`))
	p2.Host = "api.wxrelay.test"
	p2.Header.Set("Authorization", "Bearer "+chatKey)
	p2Ctx, p2Cancel := context.WithTimeout(p2.Context(), 500*time.Millisecond)
	defer p2Cancel()
	w2 := httptest.NewRecorder()
	srv.ServeHTTP(w2, p2.WithContext(p2Ctx))
	if w2.Code != http.StatusOK || !strings.Contains(w2.Body.String(), "between-polls") {
		t.Fatalf("inbound message in inter-poll gap was lost: code=%d body=%s", w2.Code, w2.Body.String())
	}

	// 4. Graceful container Stop() MUST NOT send /ilink/bot/msg/notifystop
	cleanup()
	if notifyStopHits.Load() != 0 {
		t.Fatalf("Hub.Stop() must NOT call /ilink/bot/msg/notifystop on restart, got %d hits", notifyStopHits.Load())
	}
}

func TestControlCommandsIsolationEscapeAndHotConfig(t *testing.T) {
	var (
		mu          sync.Mutex
		sentTexts   []string
		emitInbound = make(chan string, 8)
		failPush    atomic.Bool
	)

	srv, hub, chatKey, pushKey, pushPrefix, cleanup := setupTestEnv(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ilink/bot/getupdates":
			select {
			case raw := <-emitInbound:
				_, _ = w.Write([]byte(raw))
			case <-time.After(50 * time.Millisecond):
				_, _ = w.Write([]byte(`{"ret":0,"msgs":[]}`))
			}
		case "/ilink/bot/sendmessage":
			body, _ := io.ReadAll(r.Body)
			if failPush.Swap(false) {
				_, _ = w.Write([]byte(`{"ret":-2,"errmsg":"context expired"}`))
				return
			}
			var parsed struct {
				Msg struct {
					ItemList []struct {
						TextItem *struct {
							Text string `json:"text"`
						} `json:"text_item"`
					} `json:"item_list"`
				} `json:"msg"`
			}
			_ = json.Unmarshal(body, &parsed)
			if len(parsed.Msg.ItemList) > 0 && parsed.Msg.ItemList[0].TextItem != nil {
				mu.Lock()
				sentTexts = append(sentTexts, parsed.Msg.ItemList[0].TextItem.Text)
				mu.Unlock()
			}
			_, _ = w.Write([]byte(`{"ret":0}`))
		default:
			_, _ = w.Write([]byte(`{"ret":0}`))
		}
	})
	defer cleanup()

	pollOnce := func(timeout time.Duration) string {
		req := httptest.NewRequest(http.MethodPost, "http://api.wxrelay.test/ilink/bot/getupdates", strings.NewReader(`{}`))
		req.Host = "api.wxrelay.test"
		req.Header.Set("Authorization", "Bearer "+chatKey)
		ctx, cancel := context.WithTimeout(req.Context(), timeout)
		defer cancel()
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req.WithContext(ctx))
		return rec.Body.String()
	}

	// Register chat harness as active via initial short poll
	_ = pollOnce(70 * time.Millisecond)

	// Seed a pending replay item first
	_, _ = hub.Store().UpdateContextToken("owner@im.wechat", "ctx_old")
	failPush.Store(true)
	tReq := httptest.NewRequest(http.MethodPost, "http://api.wxrelay.test/"+pushPrefix+"/text", strings.NewReader(`{"text":"queued_before_wxr"}`))
	tReq.Host = "api.wxrelay.test"
	tReq.Header.Set("Authorization", "Bearer "+pushKey)
	tRec := httptest.NewRecorder()
	srv.ServeHTTP(tRec, tReq)
	if tRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 to queue pending item, got %d", tRec.Code)
	}

	// 1. Send /wxr -> intercepted (chat harness MUST NOT receive it), replies pong + triggers replay!
	emitInbound <- `{"ret":0,"get_updates_buf":"b1","msgs":[{"from_user_id":"owner@im.wechat","message_type":1,"context_token":"ctx_wxr_1","item_list":[{"type":1,"text_item":{"text":"/wxr"}}]}]}`
	time.Sleep(250 * time.Millisecond)

	gotPolled := pollOnce(120 * time.Millisecond)
	if strings.Contains(gotPolled, "/wxr") {
		t.Fatalf("/wxr must NOT be forwarded to chat harness, got: %s", gotPolled)
	}
	mu.Lock()
	joined := strings.Join(sentTexts, "\n---\n")
	sentTexts = nil
	mu.Unlock()
	if !strings.Contains(joined, "pong") || !strings.Contains(joined, "queued_before_wxr") {
		t.Fatalf("expected both pong reply and replayed message, got:\n%s", joined)
	}

	// 2. Downstream LLM commands (/ping, /status), unknown /wxr sentence, multiline text, and stranger /wxr MUST pass through untouched
	emitInbound <- `{"ret":0,"get_updates_buf":"b2","msgs":[` +
		`{"from_user_id":"owner@im.wechat","message_type":1,"context_token":"ctx_wxr_2","item_list":[{"type":1,"text_item":{"text":"/ping"}}]},` +
		`{"from_user_id":"owner@im.wechat","message_type":1,"context_token":"ctx_wxr_2","item_list":[{"type":1,"text_item":{"text":"/wxr 怎么配置"}}]},` +
		`{"from_user_id":"owner@im.wechat","message_type":1,"context_token":"ctx_wxr_2","item_list":[{"type":1,"text_item":{"text":"/wxr\n第二行日志"}}]},` +
		`{"from_user_id":"stranger@im.wechat","message_type":1,"context_token":"ctx_stranger","item_list":[{"type":1,"text_item":{"text":"/wxr"}}]}` +
		`]}`
	time.Sleep(120 * time.Millisecond)
	gotPass := pollOnce(300 * time.Millisecond)
	for _, want := range []string{"/ping", "/wxr 怎么配置", "第二行日志", "stranger@im.wechat"} {
		if !strings.Contains(gotPass, want) {
			t.Fatalf("expected %q to pass through untouched to chat harness, got: %s", want, gotPass)
		}
	}

	// 3. Mixed batch: [/wxr status, //wxr ping (escape), normal chat]
	emitInbound <- `{"ret":0,"get_updates_buf":"b3","msgs":[` +
		`{"from_user_id":"owner@im.wechat","message_type":1,"context_token":"ctx_wxr_3","item_list":[{"type":1,"text_item":{"text":"/wxr status"}}]},` +
		`{"from_user_id":"owner@im.wechat","message_type":1,"context_token":"ctx_wxr_3","item_list":[{"type":1,"text_item":{"text":"//wxr ping"}}]},` +
		`{"from_user_id":"owner@im.wechat","message_type":1,"context_token":"ctx_wxr_3","item_list":[{"type":1,"text_item":{"text":"正常对话"}}]}` +
		`]}`
	time.Sleep(200 * time.Millisecond)
	gotMixed := pollOnce(300 * time.Millisecond)
	if strings.Contains(gotMixed, "/wxr status") {
		t.Fatalf("/wxr status should have been stripped from mixed batch: %s", gotMixed)
	}
	if !strings.Contains(gotMixed, `"/wxr ping"`) || !strings.Contains(gotMixed, "正常对话") {
		t.Fatalf("expected escaped '/wxr ping' and normal chat to reach harness, got: %s", gotMixed)
	}
	mu.Lock()
	statusReply := strings.Join(sentTexts, "\n")
	sentTexts = nil
	mu.Unlock()
	if !strings.Contains(statusReply, "WxRelay 运行状态") {
		t.Fatalf("expected status reply from /wxr status, got: %q", statusReply)
	}

	// 4. Hot-update control prefix via Admin API -> #hb works immediately without restart
	admReq := httptest.NewRequest(http.MethodPost, "http://gui.wxrelay.test/api/settings/control-command", strings.NewReader(`{"enabled":true,"prefix":"#hb"}`))
	admReq.Host = "gui.wxrelay.test"
	admReq.Header.Set("X-SSL-Client-Verify", "SUCCESS")
	admReq.Header.Set("Content-Type", "application/json")
	admRec := httptest.NewRecorder()
	srv.ServeHTTP(admRec, admReq)
	if admRec.Code != http.StatusOK || !strings.Contains(admRec.Body.String(), `"prefix":"#hb"`) {
		t.Fatalf("admin control-command update failed: code=%d body=%s", admRec.Code, admRec.Body.String())
	}

	emitInbound <- `{"ret":0,"get_updates_buf":"b4","msgs":[{"from_user_id":"owner@im.wechat","message_type":1,"context_token":"ctx_wxr_4","item_list":[{"type":1,"text_item":{"text":"#hb help"}}]}]}`
	time.Sleep(200 * time.Millisecond)
	gotAfter := pollOnce(120 * time.Millisecond)
	if strings.Contains(gotAfter, "#hb help") {
		t.Fatalf("new prefix '#hb help' should have been intercepted: %s", gotAfter)
	}
	mu.Lock()
	helpReply := strings.Join(sentTexts, "\n")
	sentTexts = nil
	mu.Unlock()
	if !strings.Contains(helpReply, "#hb status") || !strings.Contains(helpReply, "##hb") {
		t.Fatalf("expected help reply reflecting new prefix #hb, got: %q", helpReply)
	}

	// 5. Multi-byte UTF-8 prefix (！wxr), UTF-8 escape (！！wxr ping), and quote-reply ref_msg passthrough
	utfReq := httptest.NewRequest(http.MethodPost, "http://gui.wxrelay.test/api/settings/control-command", strings.NewReader(`{"enabled":true,"prefix":"！wxr"}`))
	utfReq.Host = "gui.wxrelay.test"
	utfReq.Header.Set("X-SSL-Client-Verify", "SUCCESS")
	utfReq.Header.Set("Content-Type", "application/json")
	utfRec := httptest.NewRecorder()
	srv.ServeHTTP(utfRec, utfReq)
	if utfRec.Code != http.StatusOK {
		t.Fatalf("utf-8 prefix update failed: code=%d body=%s", utfRec.Code, utfRec.Body.String())
	}

	emitInbound <- `{"ret":0,"get_updates_buf":"b5","msgs":[` +
		`{"from_user_id":"owner@im.wechat","message_type":1,"context_token":"ctx_wxr_5","item_list":[{"type":1,"text_item":{"text":"！wxr"}}]},` +
		`{"from_user_id":"owner@im.wechat","message_type":1,"context_token":"ctx_wxr_5","item_list":[{"type":1,"text_item":{"text":"！！wxr ping <a&b>"},"seq":9007199254740993}]},` +
		`{"from_user_id":"owner@im.wechat","message_type":1,"context_token":"ctx_wxr_5","item_list":[{"type":1,"ref_msg":{"message_item":{"type":1}},"text_item":{"text":"！wxr"}}]}` +
		`]}`
	time.Sleep(200 * time.Millisecond)
	gotUTF := pollOnce(300 * time.Millisecond)
	if !strings.Contains(gotUTF, `"！wxr ping <a&b>"`) {
		t.Fatalf("UTF-8 escape or unescaped HTML broken: %s", gotUTF)
	}
	if !strings.Contains(gotUTF, `9007199254740993`) {
		t.Fatalf("int64 precision lost during escape rewrite: %s", gotUTF)
	}
	if !strings.Contains(gotUTF, `"ref_msg"`) {
		t.Fatalf("quote-reply message with ref_msg should pass through untouched: %s", gotUTF)
	}
}

func TestSecurityAdminCSRFAndLocalDevMode(t *testing.T) {
	srv, _, _, _, _, cleanup := setupTestEnv(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "getupdates") {
			time.Sleep(80 * time.Millisecond)
			_, _ = w.Write([]byte(`{"ret":0,"msgs":[]}`))
			return
		}
		_, _ = w.Write([]byte(`{"ret":0}`))
	})
	defer cleanup()

	// 1. Cross-site text/plain CSRF on mTLS admin endpoint -> 403 CSRF_REJECTED
	r1 := httptest.NewRequest(http.MethodPost, "http://gui.wxrelay.test/api/push-keys", strings.NewReader(`{"name":"evil"}`))
	r1.Host = "gui.wxrelay.test"
	r1.Header.Set("X-SSL-Client-Verify", "SUCCESS")
	r1.Header.Set("Content-Type", "text/plain")
	w1 := httptest.NewRecorder()
	srv.ServeHTTP(w1, r1)
	if w1.Code != http.StatusForbidden || !strings.Contains(w1.Body.String(), "CSRF_REJECTED") {
		t.Fatalf("text/plain admin POST must be blocked with 403 CSRF_REJECTED, got %d %s", w1.Code, w1.Body.String())
	}

	// 2. Cross-site Origin mismatch -> 403 CSRF_REJECTED
	r2 := httptest.NewRequest(http.MethodPost, "http://gui.wxrelay.test/api/push-keys", strings.NewReader(`{"name":"evil"}`))
	r2.Host = "gui.wxrelay.test"
	r2.Header.Set("X-SSL-Client-Verify", "SUCCESS")
	r2.Header.Set("Content-Type", "application/json")
	r2.Header.Set("Origin", "https://attacker.example.com")
	w2 := httptest.NewRecorder()
	srv.ServeHTTP(w2, r2)
	if w2.Code != http.StatusForbidden || !strings.Contains(w2.Body.String(), "CSRF_REJECTED") {
		t.Fatalf("cross-origin admin POST must be blocked, got %d %s", w2.Code, w2.Body.String())
	}

	// 3. Cross-site Sec-Fetch-Site -> 403 CSRF_REJECTED
	r3 := httptest.NewRequest(http.MethodPost, "http://gui.wxrelay.test/api/push-keys", strings.NewReader(`{"name":"evil"}`))
	r3.Host = "gui.wxrelay.test"
	r3.Header.Set("X-SSL-Client-Verify", "SUCCESS")
	r3.Header.Set("Content-Type", "application/json")
	r3.Header.Set("Sec-Fetch-Site", "cross-site")
	w3 := httptest.NewRecorder()
	srv.ServeHTTP(w3, r3)
	if w3.Code != http.StatusForbidden || !strings.Contains(w3.Body.String(), "CSRF_REJECTED") {
		t.Fatalf("cross-site Sec-Fetch-Site must be blocked, got %d %s", w3.Code, w3.Body.String())
	}

	// 4. Legitimate same-origin application/json -> 200 OK
	r4 := httptest.NewRequest(http.MethodPost, "http://gui.wxrelay.test/api/push-keys", strings.NewReader(`{"name":"legit-key"}`))
	r4.Host = "gui.wxrelay.test"
	r4.Header.Set("X-SSL-Client-Verify", "SUCCESS")
	r4.Header.Set("Content-Type", "application/json")
	r4.Header.Set("Origin", "https://gui.wxrelay.test")
	r4.Header.Set("Sec-Fetch-Site", "same-origin")
	w4 := httptest.NewRecorder()
	srv.ServeHTTP(w4, r4)
	if w4.Code != http.StatusOK || !strings.Contains(w4.Body.String(), `"legit-key"`) {
		t.Fatalf("same-origin JSON POST should succeed, got %d %s", w4.Code, w4.Body.String())
	}

	// 5. Local single-host dev mode routing (/admin and /api/*) with ADMIN_DEV_TOKEN
	devCfg := config.Config{
		DataDir:               t.TempDir(),
		MasterKey:             "dev-master",
		AdminRequireMTLS:      false,
		AdminDevToken:         "dev-secret-token",
		MaxUploadBytes:        10 << 20,
		PendingReplayEnabled:  true,
		PendingReplayTTL:      time.Hour,
		PendingReplayMaxItems: 10,
		ControlCommandEnabled: true,
		ControlCommandPrefix:  "/wxr",
	}
	devStore, err := store.Open(devCfg.DataDir, devCfg.MasterKey)
	if err != nil {
		t.Fatalf("open dev store: %v", err)
	}
	devHub := relay.NewHub(devCfg, devStore, ilink.NewClient(), notify.NewDingTalk(false, "", ""))
	devHub.Start()
	defer devHub.Stop(time.Second)
	devSrv := New(devCfg, devHub)

	d1 := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/admin?token=dev-secret-token", nil)
	dw1 := httptest.NewRecorder()
	devSrv.ServeHTTP(dw1, d1)
	if dw1.Code != http.StatusOK || !strings.Contains(dw1.Body.String(), "WxRelay") {
		t.Fatalf("local dev /admin?token= failed: %d", dw1.Code)
	}

	d2 := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/api/overview", nil)
	dw2 := httptest.NewRecorder()
	devSrv.ServeHTTP(dw2, d2)
	if dw2.Code != http.StatusUnauthorized {
		t.Fatalf("local dev /api/overview without token must be 401, got %d", dw2.Code)
	}

	d3 := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/api/overview", nil)
	d3.Header.Set("Authorization", "Bearer dev-secret-token")
	dw3 := httptest.NewRecorder()
	devSrv.ServeHTTP(dw3, d3)
	if dw3.Code != http.StatusOK || !strings.Contains(dw3.Body.String(), `"push_prefix"`) {
		t.Fatalf("local dev /api/overview with Bearer token must be 200, got %d %s", dw3.Code, dw3.Body.String())
	}
}

func TestAdversarialHardeningRegressions(t *testing.T) {
	var (
		mu             sync.Mutex
		lastSendBody   string
		notifyStopHits atomic.Int32
		presignRet     atomic.Int32
		sendSeq        atomic.Int32
		emitInbound    = make(chan string, 4)
	)

	srv, hub, chatKey, pushKey, pushPrefix, cleanup := setupTestEnv(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ilink/bot/getupdates":
			select {
			case raw := <-emitInbound:
				_, _ = w.Write([]byte(raw))
			case <-time.After(60 * time.Millisecond):
				_, _ = w.Write([]byte(`{"ret":0,"msgs":[]}`))
			}
		case "/ilink/bot/msg/notifystop":
			notifyStopHits.Add(1)
			_, _ = w.Write([]byte(`{"ret":0}`))
		case "/ilink/bot/getuploadurl":
			if ret := presignRet.Load(); ret != 0 {
				_, _ = w.Write([]byte(`{"ret":-2,"errmsg":"context expired"}`))
				return
			}
			_, _ = w.Write([]byte(`{"ret":0,"upload_full_url":"https://cdn.example/up"}`))
		case "/ilink/bot/sendmessage":
			b, _ := io.ReadAll(r.Body)
			mu.Lock()
			lastSendBody = string(b)
			mu.Unlock()
			n := sendSeq.Add(1)
			// Used for partial replay durability test: 1,2 fail (-2), 3 succeeds, 4 fails (-2)
			if n == 2 || n == 3 || n == 5 {
				_, _ = w.Write([]byte(`{"ret":-2,"errmsg":"context invalid"}`))
				return
			}
			_, _ = w.Write([]byte(`{"ret":0}`))
		default:
			_, _ = w.Write([]byte(`{"ret":0}`))
		}
	})
	defer cleanup()

	_, _ = hub.Store().UpdateContextToken("owner@im.wechat", "ctx_adv_1")

	// 1. Trailing-slash /ilink/bot/msg/notifystop/ must still be swallowed
	nsReq := httptest.NewRequest(http.MethodPost, "http://api.wxrelay.test/ilink/bot/msg/notifystop/", strings.NewReader(`{}`))
	nsReq.Host = "api.wxrelay.test"
	nsReq.Header.Set("Authorization", "Bearer "+chatKey)
	nsRec := httptest.NewRecorder()
	srv.ServeHTTP(nsRec, nsReq)
	if nsRec.Code != http.StatusOK || notifyStopHits.Load() != 0 {
		t.Fatalf("trailing-slash notifystop bypassed guard: code=%d hits=%d", nsRec.Code, notifyStopHits.Load())
	}

	// 2. PresignUpload ret=-2 -> HTTP 409 CONTEXT_TOKEN_EXPIRED
	presignRet.Store(-2)
	pReq := httptest.NewRequest(http.MethodPost, "http://api.wxrelay.test/"+pushPrefix+"/media/presign", strings.NewReader(`{"filekey":"fk1","media_type":3,"rawsize":10,"filesize":16,"rawfilemd5":"abc","aeskey":"00112233445566778899aabbccddeeff"}`))
	pReq.Host = "api.wxrelay.test"
	pReq.Header.Set("Authorization", "Bearer "+pushKey)
	pRec := httptest.NewRecorder()
	srv.ServeHTTP(pRec, pReq)
	if pRec.Code != http.StatusConflict || !strings.Contains(pRec.Body.String(), "CONTEXT_TOKEN_EXPIRED") {
		t.Fatalf("presign ret=-2 must return 409 CONTEXT_TOKEN_EXPIRED, got %d %s", pRec.Code, pRec.Body.String())
	}
	presignRet.Store(0)

	// 3. ensureProxySendDefaults preserves int64 (>2^53) and unescaped HTML (<, >, &)
	// sendSeq=1 succeeds
	proxyPayload := `{"msg":{"to_user_id":"owner@im.wechat","seq_id":9007199254740993,"item_list":[{"type":1,"text_item":{"text":"a < b && c > d"}}]}}`
	prReq := httptest.NewRequest(http.MethodPost, "http://api.wxrelay.test/ilink/bot/sendmessage", strings.NewReader(proxyPayload))
	prReq.Host = "api.wxrelay.test"
	prReq.Header.Set("Authorization", "Bearer "+chatKey)
	prRec := httptest.NewRecorder()
	srv.ServeHTTP(prRec, prReq)
	if prRec.Code != http.StatusOK {
		t.Fatalf("proxy sendmessage failed: %d %s", prRec.Code, prRec.Body.String())
	}
	mu.Lock()
	gotProxyBody := lastSendBody
	mu.Unlock()
	if !strings.Contains(gotProxyBody, "9007199254740993") || !strings.Contains(gotProxyBody, "a < b && c > d") || !strings.Contains(gotProxyBody, `"context_token":"ctx_adv_1"`) {
		t.Fatalf("proxy sendmessage corrupted int64/HTML or missed context_token: %s", gotProxyBody)
	}

	// 4. Per-item durable replay: queue 2 items (sendSeq 2 & 3 fail with -2), trigger replay -> item 1 succeeds (sendSeq 4), item 2 fails (sendSeq 5) -> pending.enc MUST still contain item 2!
	for _, txt := range []string{"durable-1", "durable-2"} {
		qReq := httptest.NewRequest(http.MethodPost, "http://api.wxrelay.test/"+pushPrefix+"/text", strings.NewReader(`{"text":"`+txt+`"}`))
		qReq.Host = "api.wxrelay.test"
		qReq.Header.Set("Authorization", "Bearer "+pushKey)
		qRec := httptest.NewRecorder()
		srv.ServeHTTP(qRec, qReq)
		if qRec.Code != http.StatusConflict {
			t.Fatalf("expected 409 for %s, got %d", txt, qRec.Code)
		}
	}
	emitInbound <- `{"ret":0,"get_updates_buf":"b_dur","msgs":[{"from_user_id":"owner@im.wechat","message_type":1,"context_token":"ctx_adv_2"}]}`
	time.Sleep(300 * time.Millisecond)

	if cnt := hub.Status().PendingReplayCount; cnt != 1 {
		t.Fatalf("expected 1 remaining item after partial replay, got %d", cnt)
	}
	rawPending, err := hub.Store().LoadPendingJSON()
	if err != nil || !strings.Contains(string(rawPending), "durable-2") || strings.Contains(string(rawPending), "durable-1") {
		t.Fatalf("pending.enc did not durably retain only durable-2: err=%v raw=%s", err, string(rawPending))
	}

	// 5. /media/send validates items and rejects empty/invalid payload
	badMedia := httptest.NewRequest(http.MethodPost, "http://api.wxrelay.test/"+pushPrefix+"/media/send", strings.NewReader(`{"items":[{"type":4}]}`))
	badMedia.Host = "api.wxrelay.test"
	badMedia.Header.Set("Authorization", "Bearer "+pushKey)
	badRec := httptest.NewRecorder()
	srv.ServeHTTP(badRec, badMedia)
	if badRec.Code != http.StatusBadRequest || !strings.Contains(badRec.Body.String(), "INVALID_ITEM") {
		t.Fatalf("invalid media item must return 400 INVALID_ITEM, got %d %s", badRec.Code, badRec.Body.String())
	}

	// 6. GET /status when logged out returns HTTP 200 with ok=false and semantic code=NOT_LOGGED_IN
	if err := hub.Logout(); err != nil {
		t.Fatalf("logout failed: %v", err)
	}
	stReq := httptest.NewRequest(http.MethodGet, "http://api.wxrelay.test/"+pushPrefix+"/status", nil)
	stReq.Host = "api.wxrelay.test"
	stReq.Header.Set("Authorization", "Bearer "+pushKey)
	stRec := httptest.NewRecorder()
	srv.ServeHTTP(stRec, stReq)
	if stRec.Code != http.StatusOK || !strings.Contains(stRec.Body.String(), `"code":"NOT_LOGGED_IN"`) {
		t.Fatalf("logged-out /status should return 200 with code=NOT_LOGGED_IN, got %d %s", stRec.Code, stRec.Body.String())
	}
}


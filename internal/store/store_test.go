package store

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStoreEncryptionAndKeys(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(dir, "test-master-secret-key")
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}

	prefix := st.PushPathPrefix()
	if prefix != FixedPushPathPrefix {
		t.Fatalf("unexpected push prefix: got %q want %q", prefix, FixedPushPathPrefix)
	}

	chatKey, created, err := st.EnsureChatKey()
	if err != nil || !created || !strings.HasPrefix(chatKey, "chat_") {
		t.Fatalf("EnsureChatKey failed: key=%q created=%v err=%v", chatKey, created, err)
	}
	if !st.ValidateChatKey(chatKey) {
		t.Fatal("ValidateChatKey should succeed")
	}

	view, pushSecret, err := st.CreatePushKey("claude-win")
	if err != nil || !strings.HasPrefix(pushSecret, "push_") {
		t.Fatalf("CreatePushKey failed: %v", err)
	}
	if st.ValidateChatKey(pushSecret) {
		t.Fatal("push key must not validate as chat key")
	}
	if _, _, ok := st.ValidatePushKey(chatKey); ok {
		t.Fatal("chat key must not validate as push key")
	}
	if id, name, ok := st.ValidatePushKey(pushSecret); !ok || id != view.ID || name != "claude-win" {
		t.Fatalf("ValidatePushKey mismatch: id=%s name=%s ok=%v", id, name, ok)
	}

	// Disable and re-test
	if err := st.SetPushKeyEnabled(view.ID, false); err != nil {
		t.Fatalf("SetPushKeyEnabled failed: %v", err)
	}
	if _, _, ok := st.ValidatePushKey(pushSecret); ok {
		t.Fatal("disabled push key must fail validation")
	}

	// Save sensitive WeChat bot_token and ensure it is encrypted on disk
	rawBotToken := "ilinkbot_super_secret_raw_token_12345"
	if err := st.SaveCredentials(Credentials{
		BotToken: rawBotToken,
		BaseURL:  "https://ilinkai.weixin.qq.com",
		BotID:    "bot_001",
		UserID:   "user_001@im.wechat",
	}); err != nil {
		t.Fatalf("SaveCredentials failed: %v", err)
	}

	diskRaw, err := os.ReadFile(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatalf("read state.json failed: %v", err)
	}
	if strings.Contains(string(diskRaw), rawBotToken) {
		t.Fatal("bot_token must never appear in plaintext on disk")
	}
	if strings.Contains(string(diskRaw), chatKey) || strings.Contains(string(diskRaw), pushSecret) {
		t.Fatal("chat_key or push_key plaintext must never appear on disk")
	}

	// Re-open with same master key
	st2, err := Open(dir, "test-master-secret-key")
	if err != nil {
		t.Fatalf("re-open failed: %v", err)
	}
	creds, ok := st2.GetCredentials()
	if !ok || creds.BotToken != rawBotToken || creds.BotID != "bot_001" {
		t.Fatalf("reloaded credentials mismatch: %+v ok=%v", creds, ok)
	}
	if st2.PushPathPrefix() != prefix {
		t.Fatalf("push prefix changed across restart: got %q want %q", st2.PushPathPrefix(), prefix)
	}
	if gotChat := st2.ChatKeySecret(); gotChat != chatKey {
		t.Fatalf("reloaded chat_key secret mismatch: got %q want %q", gotChat, chatKey)
	}
	pks := st2.ListPushKeys()
	if len(pks) != 1 || pks[0].Secret != pushSecret {
		t.Fatalf("reloaded push_key secret mismatch: %+v", pks)
	}

	// Per-user context_token isolation & encrypted pending.enc persistence across restart
	if _, err := st2.UpdateContextToken("user_001@im.wechat", "tok_owner"); err != nil {
		t.Fatalf("UpdateContextToken owner failed: %v", err)
	}
	if _, err := st2.UpdateContextToken("other@im.wechat", "tok_other"); err != nil {
		t.Fatalf("UpdateContextToken other failed: %v", err)
	}
	if u, tok, _ := st2.GetContextToken(); u != "user_001@im.wechat" || tok != "tok_owner" {
		t.Fatalf("owner context_token polluted: u=%q tok=%q", u, tok)
	}
	if u, tok, _ := st2.GetContextTokenForUser("other@im.wechat"); u != "other@im.wechat" || tok != "tok_other" {
		t.Fatalf("per-user context_token lookup failed: u=%q tok=%q", u, tok)
	}

	samplePending := []byte(`[{"id":"p1","summary":"secret msg"}]`)
	if err := st2.SavePendingJSON(samplePending); err != nil {
		t.Fatalf("SavePendingJSON failed: %v", err)
	}
	pendingDisk, err := os.ReadFile(filepath.Join(dir, "pending.enc"))
	if err != nil {
		t.Fatalf("read pending.enc failed: %v", err)
	}
	if strings.Contains(string(pendingDisk), "secret msg") {
		t.Fatal("pending.enc must not store plaintext on disk")
	}
	loadedPending, err := st2.LoadPendingJSON()
	if err != nil || string(loadedPending) != string(samplePending) {
		t.Fatalf("LoadPendingJSON mismatch: got=%q err=%v", string(loadedPending), err)
	}

	// Wrong master key must fail to decrypt
	if _, err := Open(dir, "wrong-master-key"); err == nil {
		t.Fatal("expected error when opening with wrong master key")
	}
}

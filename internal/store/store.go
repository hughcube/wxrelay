package store

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

type Credentials struct {
	BotToken  string `json:"bot_token"`
	BaseURL   string `json:"base_url"`
	BotID     string `json:"bot_id"`
	UserID    string `json:"user_id"`
	UpdatedAt int64  `json:"updated_at"`
}

type PushKeyRecord struct {
	ID              string `json:"id"`
	Name            string `json:"name"`
	Prefix          string `json:"prefix"`
	Hash            string `json:"hash"`
	EncryptedSecret string `json:"encrypted_secret,omitempty"`
	Enabled         bool   `json:"enabled"`
	CreatedAt       int64  `json:"created_at"`
	LastUsedAt      int64  `json:"last_used_at,omitempty"`
	UseCount        int64  `json:"use_count"`
}

type PushKeyView struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Prefix     string `json:"prefix"`
	Secret     string `json:"secret,omitempty"`
	Enabled    bool   `json:"enabled"`
	CreatedAt  int64  `json:"created_at"`
	LastUsedAt int64  `json:"last_used_at,omitempty"`
	UseCount   int64  `json:"use_count"`
}

type ContextTokenEntry struct {
	Token     string `json:"token"`
	UpdatedAt int64  `json:"updated_at"`
}

const (
	FixedPushPathPrefix = "p_9f3c7a1e8b4d2f60"
	maxContextTokens    = 1000
)

type persistedState struct {
	Version              int                           `json:"version"`
	ChatKeyHash          string                        `json:"chat_key_hash"`
	ChatKeyPrefix        string                        `json:"chat_key_prefix"`
	EncryptedChatKey     string                        `json:"encrypted_chat_key,omitempty"`
	ChatKeyRotatedAt     int64                         `json:"chat_key_rotated_at"`
	PushKeys             map[string]*PushKeyRecord     `json:"push_keys"`
	EncryptedBotToken    string                        `json:"encrypted_bot_token,omitempty"`
	UpstreamBaseURL      string                        `json:"upstream_base_url,omitempty"`
	BotID                string                        `json:"bot_id,omitempty"`
	OwnerUserID          string                        `json:"owner_user_id,omitempty"`
	LoginUpdatedAt       int64                         `json:"login_updated_at,omitempty"`
	GetUpdatesBuf        string                        `json:"get_updates_buf,omitempty"`
	ContextTokens        map[string]*ContextTokenEntry `json:"context_tokens,omitempty"`
	// Legacy single-slot fields kept for seamless migration on load()
	ContextToken         string                        `json:"context_token,omitempty"`
	ContextTokenUserID   string                        `json:"context_token_user_id,omitempty"`
	ContextTokenUpdated   int64                         `json:"context_token_updated_at,omitempty"`
	PendingReplayEnabled  *bool                         `json:"pending_replay_enabled,omitempty"`
	ControlCommandEnabled *bool                         `json:"control_command_enabled,omitempty"`
	ControlCommandPrefix  string                        `json:"control_command_prefix,omitempty"`
}

type Store struct {
	mu             sync.RWMutex
	dataDir        string
	statePath      string
	pendingPath    string
	masterKey      [32]byte
	state          persistedState
	botToken       string           // decrypted in-memory copy
	contextSavedAt map[string]int64 // last persisted timestamp per user for accurate 60s debounce
}

func Open(dataDir, masterKeyRaw string) (*Store, error) {
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, fmt.Errorf("create data dir: %w", err)
	}

	mk, err := resolveMasterKey(dataDir, masterKeyRaw)
	if err != nil {
		return nil, err
	}

	s := &Store{
		dataDir:        dataDir,
		statePath:      filepath.Join(dataDir, "state.json"),
		pendingPath:    filepath.Join(dataDir, "pending.enc"),
		masterKey:      mk,
		contextSavedAt: make(map[string]int64),
	}

	if err := s.load(); err != nil {
		return nil, err
	}

	if s.state.PushKeys == nil {
		s.state.PushKeys = make(map[string]*PushKeyRecord)
		if err := s.saveLocked(); err != nil {
			return nil, err
		}
	}
	if s.state.ContextTokens == nil {
		s.state.ContextTokens = make(map[string]*ContextTokenEntry)
	}
	for uid, entry := range s.state.ContextTokens {
		if entry != nil {
			s.contextSavedAt[uid] = entry.UpdatedAt
		}
	}

	return s, nil
}

func resolveMasterKey(dataDir, raw string) ([32]byte, error) {
	var out [32]byte
	if raw == "" {
		keyPath := filepath.Join(dataDir, ".master.key")
		b, err := os.ReadFile(keyPath)
		if err == nil && len(strings.TrimSpace(string(b))) >= 32 {
			raw = strings.TrimSpace(string(b))
		} else {
			buf := make([]byte, 32)
			if _, err := rand.Read(buf); err != nil {
				return out, fmt.Errorf("generate master key: %w", err)
			}
			raw = hex.EncodeToString(buf)
			if err := atomicWriteFile(keyPath, []byte(raw+"\n"), 0o600); err != nil {
				return out, fmt.Errorf("save master key: %w", err)
			}
		}
	}
	out = sha256.Sum256([]byte(raw))
	return out, nil
}

func generateSecret(prefix string, byteLen int) (string, error) {
	buf := make([]byte, byteLen)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return prefix + hex.EncodeToString(buf), nil
}

func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func maskPrefix(token string) string {
	if len(token) <= 12 {
		return token + "..."
	}
	return token[:12] + "..."
}

func (s *Store) encrypt(plaintext string) (string, error) {
	if plaintext == "" {
		return "", nil
	}
	block, err := aes.NewCipher(s.masterKey[:])
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	ct := gcm.Seal(nonce, nonce, []byte(plaintext), nil)
	return base64.StdEncoding.EncodeToString(ct), nil
}

func (s *Store) decrypt(encoded string) (string, error) {
	if encoded == "" {
		return "", nil
	}
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return "", err
	}
	block, err := aes.NewCipher(s.masterKey[:])
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	if len(raw) < gcm.NonceSize() {
		return "", errors.New("ciphertext too short")
	}
	nonce, ct := raw[:gcm.NonceSize()], raw[gcm.NonceSize():]
	pt, err := gcm.Open(nil, nonce, ct, nil)
	if err != nil {
		return "", err
	}
	return string(pt), nil
}

func (s *Store) load() error {
	raw, err := os.ReadFile(s.statePath)
	if errors.Is(err, os.ErrNotExist) {
		s.state = persistedState{
			Version:  1,
			PushKeys: make(map[string]*PushKeyRecord),
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("read state: %w", err)
	}
	var st persistedState
	if err := json.Unmarshal(raw, &st); err != nil {
		return fmt.Errorf("parse state: %w", err)
	}
	if st.PushKeys == nil {
		st.PushKeys = make(map[string]*PushKeyRecord)
	}
	if st.ContextTokens == nil {
		st.ContextTokens = make(map[string]*ContextTokenEntry)
	}
	// Migrate legacy single-slot context_token into per-user map
	if st.ContextToken != "" {
		uid := st.ContextTokenUserID
		if uid == "" {
			uid = st.OwnerUserID
		}
		if uid != "" {
			if _, exists := st.ContextTokens[uid]; !exists {
				st.ContextTokens[uid] = &ContextTokenEntry{
					Token:     st.ContextToken,
					UpdatedAt: st.ContextTokenUpdated,
				}
			}
		}
		st.ContextToken = ""
		st.ContextTokenUserID = ""
		st.ContextTokenUpdated = 0
	}
	if st.EncryptedBotToken != "" {
		tok, err := s.decrypt(st.EncryptedBotToken)
		if err != nil {
			return fmt.Errorf("decrypt bot_token (check MASTER_KEY): %w", err)
		}
		s.botToken = tok
	}
	s.state = st
	return nil
}

func (s *Store) saveLocked() error {
	s.state.Version = 1
	data, err := json.MarshalIndent(s.state, "", "  ")
	if err != nil {
		return err
	}
	return atomicWriteFile(s.statePath, data, 0o600)
}

func atomicWriteFile(path string, data []byte, perm os.FileMode) error {
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	_ = os.Chmod(path, perm)
	return nil
}

// ── Push Path Prefix ───────────────────────────────────────

func (s *Store) PushPathPrefix() string {
	return FixedPushPathPrefix
}

// ── Chat Key (for /ilink/bot/*) ────────────────────────────

func (s *Store) EnsureChatKey() (plaintext string, created bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state.ChatKeyHash != "" {
		return "", false, nil
	}
	key, err := generateSecret("chat_", 24)
	if err != nil {
		return "", false, err
	}
	enc, err := s.encrypt(key)
	if err != nil {
		return "", false, err
	}
	s.state.ChatKeyHash = hashToken(key)
	s.state.ChatKeyPrefix = maskPrefix(key)
	s.state.EncryptedChatKey = enc
	s.state.ChatKeyRotatedAt = time.Now().Unix()
	if err := s.saveLocked(); err != nil {
		return "", false, err
	}
	return key, true, nil
}

func (s *Store) RotateChatKey() (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key, err := generateSecret("chat_", 24)
	if err != nil {
		return "", err
	}
	enc, err := s.encrypt(key)
	if err != nil {
		return "", err
	}
	s.state.ChatKeyHash = hashToken(key)
	s.state.ChatKeyPrefix = maskPrefix(key)
	s.state.EncryptedChatKey = enc
	s.state.ChatKeyRotatedAt = time.Now().Unix()
	if err := s.saveLocked(); err != nil {
		return "", err
	}
	return key, nil
}

func (s *Store) ChatKeyMeta() (prefix string, rotatedAt int64) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.state.ChatKeyPrefix, s.state.ChatKeyRotatedAt
}

func (s *Store) ChatKeySecret() string {
	s.mu.RLock()
	enc := s.state.EncryptedChatKey
	s.mu.RUnlock()
	if enc == "" {
		return ""
	}
	pt, err := s.decrypt(enc)
	if err != nil {
		return ""
	}
	return pt
}

func (s *Store) ValidateChatKey(candidate string) bool {
	if !strings.HasPrefix(candidate, "chat_") {
		return false
	}
	s.mu.RLock()
	expected := s.state.ChatKeyHash
	s.mu.RUnlock()
	if expected == "" {
		return false
	}
	got := hashToken(candidate)
	return subtle.ConstantTimeCompare([]byte(got), []byte(expected)) == 1
}

// ── Push Keys (for /<prefix>/*) ────────────────────────────

func (s *Store) CreatePushKey(name string) (PushKeyView, string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return PushKeyView{}, "", errors.New("key name is required")
	}
	if len(name) > 64 {
		return PushKeyView{}, "", errors.New("key name too long (max 64)")
	}
	id, err := generateSecret("pk_", 8)
	if err != nil {
		return PushKeyView{}, "", err
	}
	secret, err := generateSecret("push_", 24)
	if err != nil {
		return PushKeyView{}, "", err
	}

	encSecret, err := s.encrypt(secret)
	if err != nil {
		return PushKeyView{}, "", err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	rec := &PushKeyRecord{
		ID:              id,
		Name:            name,
		Prefix:          maskPrefix(secret),
		Hash:            hashToken(secret),
		EncryptedSecret: encSecret,
		Enabled:         true,
		CreatedAt:       time.Now().Unix(),
	}
	s.state.PushKeys[id] = rec
	if err := s.saveLocked(); err != nil {
		delete(s.state.PushKeys, id)
		return PushKeyView{}, "", err
	}
	return PushKeyView{
		ID:        rec.ID,
		Name:      rec.Name,
		Prefix:    rec.Prefix,
		Secret:    secret,
		Enabled:   rec.Enabled,
		CreatedAt: rec.CreatedAt,
	}, secret, nil
}

func (s *Store) ListPushKeys() []PushKeyView {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]PushKeyView, 0, len(s.state.PushKeys))
	for _, rec := range s.state.PushKeys {
		secret := ""
		if rec.EncryptedSecret != "" {
			if pt, err := s.decrypt(rec.EncryptedSecret); err == nil {
				secret = pt
			}
		}
		out = append(out, PushKeyView{
			ID:         rec.ID,
			Name:       rec.Name,
			Prefix:     rec.Prefix,
			Secret:     secret,
			Enabled:    rec.Enabled,
			CreatedAt:  rec.CreatedAt,
			LastUsedAt: rec.LastUsedAt,
			UseCount:   rec.UseCount,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].CreatedAt > out[j].CreatedAt
	})
	return out
}

func (s *Store) SetPushKeyEnabled(id string, enabled bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.state.PushKeys[id]
	if !ok {
		return errors.New("push key not found")
	}
	rec.Enabled = enabled
	return s.saveLocked()
}

func (s *Store) DeletePushKey(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.state.PushKeys[id]; !ok {
		return errors.New("push key not found")
	}
	delete(s.state.PushKeys, id)
	return s.saveLocked()
}

func (s *Store) ValidatePushKey(candidate string) (keyID string, keyName string, ok bool) {
	if !strings.HasPrefix(candidate, "push_") {
		return "", "", false
	}
	got := []byte(hashToken(candidate))

	// Fast-path check under read lock to avoid write-lock contention on invalid keys
	s.mu.RLock()
	matchedID := ""
	for _, rec := range s.state.PushKeys {
		if !rec.Enabled {
			continue
		}
		if subtle.ConstantTimeCompare(got, []byte(rec.Hash)) == 1 {
			matchedID = rec.ID
			break
		}
	}
	s.mu.RUnlock()
	if matchedID == "" {
		return "", "", false
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	rec, exists := s.state.PushKeys[matchedID]
	if !exists || !rec.Enabled {
		return "", "", false
	}
	now := time.Now().Unix()
	rec.UseCount++
	shouldSave := now-rec.LastUsedAt >= 60
	rec.LastUsedAt = now
	if shouldSave {
		_ = s.saveLocked()
	}
	return rec.ID, rec.Name, true
}

// ── Upstream WeChat Credentials & Context Token ────────────

func (s *Store) SaveCredentials(creds Credentials) error {
	enc, err := s.encrypt(creds.BotToken)
	if err != nil {
		return fmt.Errorf("encrypt bot_token: %w", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// Switching to a different bot or owner clears stale cursor and per-user context_tokens
	botChanged := s.state.BotID != "" && creds.BotID != "" && s.state.BotID != creds.BotID
	ownerChanged := s.state.OwnerUserID != "" && creds.UserID != "" && s.state.OwnerUserID != creds.UserID
	if botChanged || ownerChanged {
		s.state.GetUpdatesBuf = ""
		s.state.ContextTokens = make(map[string]*ContextTokenEntry)
		s.contextSavedAt = make(map[string]int64)
	}
	s.botToken = creds.BotToken
	s.state.EncryptedBotToken = enc
	s.state.UpstreamBaseURL = strings.TrimRight(creds.BaseURL, "/")
	s.state.BotID = creds.BotID
	if creds.UserID != "" {
		s.state.OwnerUserID = creds.UserID
	}
	s.state.LoginUpdatedAt = time.Now().Unix()
	return s.saveLocked()
}

func (s *Store) ClearCredentials() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.botToken = ""
	s.state.EncryptedBotToken = ""
	s.state.BotID = ""
	s.state.OwnerUserID = ""
	s.state.LoginUpdatedAt = 0
	s.state.GetUpdatesBuf = ""
	s.state.ContextTokens = make(map[string]*ContextTokenEntry)
	s.contextSavedAt = make(map[string]int64)
	return s.saveLocked()
}

func (s *Store) OwnerUserID() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.state.OwnerUserID
}

func (s *Store) GetCredentials() (Credentials, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.botToken == "" {
		return Credentials{}, false
	}
	return Credentials{
		BotToken:  s.botToken,
		BaseURL:   s.state.UpstreamBaseURL,
		BotID:     s.state.BotID,
		UserID:    s.state.OwnerUserID,
		UpdatedAt: s.state.LoginUpdatedAt,
	}, true
}

func (s *Store) GetUpdatesBuf() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.state.GetUpdatesBuf
}

func (s *Store) SetUpdatesBuf(buf string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state.GetUpdatesBuf == buf {
		return nil
	}
	s.state.GetUpdatesBuf = buf
	return s.saveLocked()
}

func (s *Store) UpdateContextToken(userID, token string) (changed bool, err error) {
	userID = strings.TrimSpace(userID)
	token = strings.TrimSpace(token)
	if userID == "" || token == "" {
		return false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state.ContextTokens == nil {
		s.state.ContextTokens = make(map[string]*ContextTokenEntry)
	}
	now := time.Now().Unix()
	prev := s.state.ContextTokens[userID]
	same := prev != nil && prev.Token == token
	if s.state.OwnerUserID == "" {
		s.state.OwnerUserID = userID
	}
	// Persist immediately if token changed, otherwise debounce disk writes to every 60s
	lastSaved := s.contextSavedAt[userID]
	if same && now-lastSaved < 60 {
		prev.UpdatedAt = now
		return false, nil
	}
	s.state.ContextTokens[userID] = &ContextTokenEntry{
		Token:     token,
		UpdatedAt: now,
	}
	s.pruneContextTokensLocked()
	if err := s.saveLocked(); err != nil {
		return false, err
	}
	s.contextSavedAt[userID] = now
	return !same, nil
}

func (s *Store) pruneContextTokensLocked() {
	for len(s.state.ContextTokens) > maxContextTokens {
		var oldestUID string
		var oldestTS int64
		for uid, entry := range s.state.ContextTokens {
			if uid == s.state.OwnerUserID {
				continue
			}
			ts := int64(0)
			if entry != nil {
				ts = entry.UpdatedAt
			}
			if oldestUID == "" || ts < oldestTS {
				oldestUID = uid
				oldestTS = ts
			}
		}
		if oldestUID == "" {
			break
		}
		delete(s.state.ContextTokens, oldestUID)
		delete(s.contextSavedAt, oldestUID)
	}
}

func (s *Store) GetContextTokenForUser(targetUserID string) (resolvedUserID string, token string, updatedAt int64) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	uid := strings.TrimSpace(targetUserID)
	if uid == "" {
		uid = s.state.OwnerUserID
	}
	if uid != "" {
		if entry, ok := s.state.ContextTokens[uid]; ok && entry != nil {
			return uid, entry.Token, entry.UpdatedAt
		}
		return uid, "", 0
	}
	// Fallback only when OwnerUserID is unknown: pick most recently active user
	var bestUID string
	var best *ContextTokenEntry
	for u, entry := range s.state.ContextTokens {
		if entry != nil && entry.Token != "" && (best == nil || entry.UpdatedAt > best.UpdatedAt) {
			bestUID = u
			best = entry
		}
	}
	if best != nil {
		return bestUID, best.Token, best.UpdatedAt
	}
	return "", "", 0
}

func (s *Store) GetContextToken() (userID string, token string, updatedAt int64) {
	return s.GetContextTokenForUser("")
}

// ── Encrypted Persistent Pending Replay Queue ──────────────

func (s *Store) SavePendingJSON(raw []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(raw) == 0 {
		if err := os.Remove(s.pendingPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	enc, err := s.encrypt(string(raw))
	if err != nil {
		return fmt.Errorf("encrypt pending queue: %w", err)
	}
	return atomicWriteFile(s.pendingPath, []byte(enc), 0o600)
}

func (s *Store) LoadPendingJSON() ([]byte, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	raw, err := os.ReadFile(s.pendingPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	enc := strings.TrimSpace(string(raw))
	if enc == "" {
		return nil, nil
	}
	pt, err := s.decrypt(enc)
	if err != nil {
		return nil, fmt.Errorf("decrypt pending queue: %w", err)
	}
	return []byte(pt), nil
}

func (s *Store) PendingReplayEnabled(defaultVal bool) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.state.PendingReplayEnabled == nil {
		return defaultVal
	}
	return *s.state.PendingReplayEnabled
}

func (s *Store) SetPendingReplayEnabled(enabled bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state.PendingReplayEnabled = &enabled
	return s.saveLocked()
}

func ValidateControlPrefix(prefix string) (string, error) {
	p := strings.TrimSpace(prefix)
	rc := utf8.RuneCountInString(p)
	if rc < 2 || rc > 24 {
		return "", errors.New("control command prefix length must be 2..24 characters")
	}
	for _, r := range p {
		if r <= 0x20 || r == 0x7f {
			return "", errors.New("control command prefix must not contain whitespace or control characters")
		}
	}
	return p, nil
}

func (s *Store) ControlCommandConfig(defaultEnabled bool, defaultPrefix string) (enabled bool, prefix string) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	enabled = defaultEnabled
	if s.state.ControlCommandEnabled != nil {
		enabled = *s.state.ControlCommandEnabled
	}
	prefix = strings.TrimSpace(s.state.ControlCommandPrefix)
	if prefix == "" {
		prefix = strings.TrimSpace(defaultPrefix)
	}
	if prefix == "" {
		prefix = "/wxr"
	}
	return enabled, prefix
}

func (s *Store) SetControlCommandConfig(enabled bool, prefix string) (string, error) {
	cleaned, err := ValidateControlPrefix(prefix)
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state.ControlCommandEnabled = &enabled
	s.state.ControlCommandPrefix = cleaned
	if err := s.saveLocked(); err != nil {
		return "", err
	}
	return cleaned, nil
}

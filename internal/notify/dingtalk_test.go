package notify

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestDingTalkSignAndCooldown(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("timestamp") == "" || q.Get("sign") == "" {
			t.Errorf("missing timestamp or sign query params: %s", r.URL.RawQuery)
		}
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok"}`))
	}))
	defer srv.Close()

	dt := NewDingTalk(true, srv.URL+"?access_token=dummy", "SECdummysecret")
	sent1, err := dt.SendMarkdown(context.Background(), "ev1", time.Minute, "t", "body")
	if err != nil || !sent1 {
		t.Fatalf("first send failed: sent=%v err=%v", sent1, err)
	}
	sent2, err := dt.SendMarkdown(context.Background(), "ev1", time.Minute, "t", "body")
	if err != nil || sent2 {
		t.Fatalf("second send should be deduplicated: sent=%v err=%v", sent2, err)
	}
	if hits.Load() != 1 {
		t.Fatalf("expected 1 HTTP hit, got %d", hits.Load())
	}

	dt.ResetCooldown("ev1")
	sent3, err := dt.SendMarkdown(context.Background(), "ev1", time.Minute, "t", "body")
	if err != nil || !sent3 || hits.Load() != 2 {
		t.Fatalf("after reset send should succeed: sent=%v err=%v hits=%d", sent3, err, hits.Load())
	}
}

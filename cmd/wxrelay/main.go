package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	qrcode "github.com/skip2/go-qrcode"

	"github.com/hughcube/wxrelay/internal/config"
	"github.com/hughcube/wxrelay/internal/ilink"
	"github.com/hughcube/wxrelay/internal/notify"
	"github.com/hughcube/wxrelay/internal/relay"
	"github.com/hughcube/wxrelay/internal/server"
	"github.com/hughcube/wxrelay/internal/store"
)

func main() {
	cfg := config.Load()
	st, err := store.Open(cfg.DataDir, cfg.MasterKey)
	if err != nil {
		log.Fatalf("open store failed: %v", err)
	}

	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "login":
			runCLILogin(cfg, st)
			return
		case "key-create":
			if len(os.Args) < 3 {
				log.Fatalf("usage: wxrelay key-create <name>")
			}
			view, secret, err := st.CreatePushKey(os.Args[2])
			if err != nil {
				log.Fatalf("create push key failed: %v", err)
			}
			fmt.Printf("ID: %s\nName: %s\nPushPrefix: /%s\nPushKey: %s\n", view.ID, view.Name, st.PushPathPrefix(), secret)
			return
		case "chat-key-rotate":
			key, err := st.RotateChatKey()
			if err != nil {
				log.Fatalf("rotate chat key failed: %v", err)
			}
			fmt.Printf("New CHAT_KEY: %s\n", key)
			return
		}
	}

	if chatKey, created, err := st.EnsureChatKey(); err != nil {
		log.Fatalf("ensure chat key failed: %v", err)
	} else if created {
		log.Printf("[init] Generated initial CHAT_KEY (encrypted at rest; viewable in Admin UI): %s", chatKey)
	}

	if !cfg.AdminRequireMTLS && cfg.AdminDevToken == "" {
		log.Printf("[SECURITY WARNING] ADMIN_REQUIRE_MTLS=false and ADMIN_DEV_TOKEN is empty; ensure your reverse proxy enforces strong authentication on ADMIN_HOST!")
	}

	cli := ilink.NewClient()
	dt := notify.NewDingTalk(cfg.DingTalkEnabled, cfg.DingTalkURL, cfg.DingTalkSecret)
	hub := relay.NewHub(cfg, st, cli, dt)
	hub.Start()

	srv := server.New(cfg, hub)
	httpServer := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           srv,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	log.Printf("[wxrelay] listening on %s | api_host=%q | admin_host=%q | push_prefix=/%s | mtls_required=%v | dingtalk=%v",
		cfg.ListenAddr, cfg.APIHost, cfg.AdminHost, st.PushPathPrefix(), cfg.AdminRequireMTLS, dt.Enabled())

	errCh := make(chan error, 1)
	go func() {
		if err := httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			errCh <- err
		}
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	select {
	case err := <-errCh:
		log.Fatalf("[wxrelay] server error: %v", err)
	case sig := <-sigCh:
		log.Printf("[wxrelay] received %s, shutting down gracefully...", sig)
	}

	// Unblock downstream long-polling getupdates first so HTTP shutdown finishes immediately
	// Keep total shutdown budget well under Docker's 30s stop_grace_period (10s + 8s = 18s).
	hub.BeginShutdown()
	shutCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = httpServer.Shutdown(shutCtx)
	hub.Stop(8 * time.Second)
	log.Printf("[wxrelay] stopped cleanly")
}

func runCLILogin(cfg config.Config, st *store.Store) {
	cli := ilink.NewClient()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	qr, err := cli.FetchQRCode(ctx, cfg.ILinkBaseURL)
	if err != nil {
		log.Fatalf("fetch qrcode failed: %v", err)
	}
	if q, err := qrcode.New(qr.QRCodeImgContent, qrcode.Medium); err == nil {
		fmt.Println(q.ToSmallString(false))
	}
	fmt.Printf("QR URL: %s\nWaiting for scan...\n", qr.QRCodeImgContent)

	for {
		stResp, err := cli.PollQRStatus(ctx, cfg.ILinkBaseURL, qr.QRCode)
		if err != nil {
			log.Fatalf("poll qrcode status failed: %v", err)
		}
		switch stResp.Status {
		case "wait":
			time.Sleep(1 * time.Second)
		case "scaned":
			fmt.Println("Scanned! Please confirm on your phone...")
			time.Sleep(1 * time.Second)
		case "expired":
			log.Fatalf("QR code expired, please retry")
		case "confirmed":
			baseURL := stResp.BaseURL
			if baseURL == "" {
				baseURL = cfg.ILinkBaseURL
			}
			if err := st.SaveCredentials(store.Credentials{
				BotToken: stResp.BotToken,
				BaseURL:  baseURL,
				BotID:    stResp.ILinkBotID,
				UserID:   stResp.ILinkUserID,
			}); err != nil {
				log.Fatalf("save credentials failed: %v", err)
			}
			fmt.Printf("Login confirmed! bot_id=%s user_id=%s\n", stResp.ILinkBotID, stResp.ILinkUserID)
			return
		default:
			time.Sleep(1 * time.Second)
		}
	}
}

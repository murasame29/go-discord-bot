package main

import (
	"crypto/ed25519"
	"encoding/hex"
	"errors"
	"log"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

type config struct {
	publicKey                 ed25519.PublicKey
	appID                     string
	allowed                   map[string]bool
	webhookURL, webhookSecret string
	mcpSecret                 string
}

func loadConfig(env func(string) string) (config, error) {
	key, err := hex.DecodeString(env("DISCORD_PUBLIC_KEY"))
	if err != nil || len(key) != ed25519.PublicKeySize {
		return config{}, errors.New("DISCORD_PUBLIC_KEY must be a 32-byte hex public key")
	}
	appID := env("DISCORD_APPLICATION_ID")
	if !snowflake(appID) {
		return config{}, errors.New("DISCORD_APPLICATION_ID must be a Discord ID")
	}
	allowed := map[string]bool{}
	for _, id := range strings.Split(env("DISCORD_ALLOWED_USER_IDS"), ",") {
		id = strings.TrimSpace(id)
		if !snowflake(id) {
			return config{}, errors.New("DISCORD_ALLOWED_USER_IDS must contain comma-separated Discord IDs")
		}
		allowed[id] = true
	}
	webhook := env("DEVIN_WEBHOOK_URL")
	parsed, err := url.Parse(webhook)
	if err != nil || parsed.Scheme != "https" || parsed.Hostname() == "" ||
		parsed.User != nil || parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" {
		return config{}, errors.New("DEVIN_WEBHOOK_URL must be an HTTPS URL without credentials, query, or fragment")
	}
	webhookSecret := env("DEVIN_WEBHOOK_SECRET")
	mcpSecret := env("DISCORD_MCP_TOKEN")
	if webhookSecret == "" || len(mcpSecret) < 32 || webhookSecret == mcpSecret {
		return config{}, errors.New("provide distinct DEVIN_WEBHOOK_SECRET and DISCORD_MCP_TOKEN (at least 32 bytes)")
	}
	return config{key, appID, allowed, webhook, webhookSecret, mcpSecret}, nil
}

func main() {
	cfg, err := loadConfig(os.Getenv)
	if err != nil {
		log.Fatal(err)
	}
	addr := os.Getenv("LISTEN_ADDR")
	if addr == "" {
		addr = "127.0.0.1:8080"
	}
	client := &http.Client{
		Timeout: 8 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	bridge := newBridge(cfg, client, "https://discord.com/api/v10")
	go func() {
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for now := range ticker.C {
			bridge.prune(now)
		}
	}()
	server := &http.Server{
		Addr: addr, Handler: bridge.handler(),
		ReadHeaderTimeout: time.Second, ReadTimeout: 2 * time.Second,
		WriteTimeout: 15 * time.Second, IdleTimeout: 30 * time.Second,
	}
	log.Fatal(server.ListenAndServe())
}

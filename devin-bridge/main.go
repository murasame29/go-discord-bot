package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"
)

type config struct {
	botToken                  string
	allowed                   map[string]bool
	webhookURL, webhookSecret string
	mcpSecret                 string
}

func loadConfig(env func(string) string) (config, error) {
	token := strings.TrimSpace(env("DISCORD_BOT_TOKEN"))
	if token == "" {
		return config{}, errors.New("DISCORD_BOT_TOKEN is required")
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
	return config{token, allowed, webhook, webhookSecret, mcpSecret}, nil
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
	session, err := discordgo.New("Bot " + cfg.botToken)
	if err != nil {
		log.Fatal("Discord session could not be created")
	}
	session.Client = client
	session.Identify.Intents = discordgo.IntentsGuilds | discordgo.IntentsGuildMessages | discordgo.IntentMessageContent
	session.SyncEvents = true
	bot, err := session.User("@me")
	if err != nil || bot == nil || !bot.Bot || !snowflake(bot.ID) {
		log.Fatal("Discord bot identity could not be verified")
	}
	bridge := newBridge(cfg, client, discordSession{session, bot.ID}, bot.ID)
	incoming := make(chan discordgo.Message, 64)
	session.AddHandler(func(_ *discordgo.Session, event *discordgo.MessageCreate) {
		if bridge.eligible(event.Message) {
			select {
			case incoming <- *event.Message:
			default:
				log.Print("Discord event queue is full; message skipped")
			}
		}
	})
	go func() {
		for message := range incoming {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			bridge.onMessage(ctx, &message)
			cancel()
		}
	}()
	if err := session.Open(); err != nil {
		log.Fatal("Could not connect to the Discord Gateway; check the bot token and Message Content Intent")
	}
	defer session.Close()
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

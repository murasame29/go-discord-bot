package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	botID    = "100000000000000001"
	guildID  = "100000000000000002"
	parentID = "100000000000000003"
	userID   = "100000000000000004"
	threadID = "100000000000000005"
	mcpToken = "test-only-mcp-bearer-credential-000000000000"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func gatewayMessage(id int, channel, author, content string, mention bool) *discordgo.Message {
	m := &discordgo.Message{
		ID: fmt.Sprintf("100000000000%06d", id), ChannelID: channel, GuildID: guildID,
		Content: content, Timestamp: time.Now(), Author: &discordgo.User{ID: author},
	}
	if mention {
		m.Mentions = []*discordgo.User{{ID: botID}}
	}
	return m
}

func readJSON[T any](t *testing.T, body *http.Request) T {
	t.Helper()
	var payload T
	if err := json.NewDecoder(body.Body).Decode(&payload); err != nil {
		t.Error(err)
	}
	return payload
}

func receive[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case got := <-ch:
		return got
	case <-time.After(2 * time.Second):
		t.Fatal("expected an outgoing request")
		panic("unreachable")
	}
}

func TestBridgeRoundTrip(t *testing.T) {
	const privateThread = "100000000000000010"
	const inactiveThread = "100000000000000011"
	const otherUser = "100000000000000012"
	const otherGuild = "100000000000000013"
	const otherParent = "100000000000000014"
	const noWriteParent = "100000000000000015"
	const noWriteThread = "100000000000000016"
	const lockedThread = "100000000000000017"
	events := make(chan map[string]string, 32)
	replies := make(chan struct {
		Thread string
		Body   map[string]json.RawMessage
	}, 16)
	creates := make(chan string, 4)
	webhook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.Header.Get("X-Webhook-Secret") != "test-webhook-secret" {
			t.Error("Devin webhook method or authentication is wrong")
		}
		events <- readJSON[map[string]string](t, r)
		w.WriteHeader(http.StatusAccepted)
	}))
	defer webhook.Close()

	thread := &discordgo.Channel{ID: threadID, GuildID: guildID, ParentID: parentID, Type: discordgo.ChannelTypeGuildPublicThread}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.Header.Get("Authorization") != "Bot test-credential" {
			t.Errorf("unexpected Discord request: %s %s", r.Method, r.URL.Path)
		}
		parts := strings.Split(r.URL.Path, "/")
		switch {
		case strings.HasSuffix(r.URL.Path, "/threads"):
			creates <- r.URL.Path
			_ = json.NewEncoder(w).Encode(thread)
		case strings.HasSuffix(r.URL.Path, "/messages"):
			replies <- struct {
				Thread string
				Body   map[string]json.RawMessage
			}{parts[len(parts)-2], readJSON[map[string]json.RawMessage](t, r)}
			_, _ = w.Write([]byte("{}"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer api.Close()
	session, err := discordgo.New("Bot test-credential")
	if err != nil {
		t.Fatal(err)
	}
	apiURL, err := url.Parse(api.URL)
	if err != nil {
		t.Fatal(err)
	}
	session.Client = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		request := r.Clone(r.Context())
		request.URL.Host, request.URL.Scheme = apiURL.Host, apiURL.Scheme
		return http.DefaultTransport.RoundTrip(request)
	})}
	bot := &discordgo.User{ID: botID, Bot: true}
	all := int64(discordgo.PermissionViewChannel | discordgo.PermissionCreatePublicThreads | discordgo.PermissionSendMessagesInThreads)
	addGuild := func(id string, channels, threads []*discordgo.Channel) {
		t.Helper()
		err := session.State.GuildAdd(&discordgo.Guild{ID: id, Channels: channels, Threads: threads,
			Roles: []*discordgo.Role{{ID: id, Permissions: all}}, Members: []*discordgo.Member{{GuildID: id, User: bot}}})
		if err != nil {
			t.Fatal(err)
		}
	}
	addGuild(guildID, []*discordgo.Channel{
		{ID: parentID, GuildID: guildID, Type: discordgo.ChannelTypeGuildText},
		{ID: noWriteParent, GuildID: guildID, Type: discordgo.ChannelTypeGuildText,
			PermissionOverwrites: []*discordgo.PermissionOverwrite{{ID: guildID, Deny: discordgo.PermissionSendMessagesInThreads}}},
	}, []*discordgo.Channel{
		thread,
		{ID: inactiveThread, GuildID: guildID, ParentID: parentID, Type: discordgo.ChannelTypeGuildPublicThread},
		{ID: noWriteThread, GuildID: guildID, ParentID: noWriteParent, Type: discordgo.ChannelTypeGuildPublicThread},
		{ID: lockedThread, GuildID: guildID, ParentID: parentID, Type: discordgo.ChannelTypeGuildPublicThread,
			ThreadMetadata: &discordgo.ThreadMetadata{Locked: true}},
	})
	addGuild(otherGuild, []*discordgo.Channel{{ID: otherParent, GuildID: otherGuild, Type: discordgo.ChannelTypeGuildForum}},
		[]*discordgo.Channel{{ID: privateThread, GuildID: otherGuild, ParentID: otherParent, Type: discordgo.ChannelTypeGuildPrivateThread}})

	cfg := config{allowed: map[string]bool{userID: true}, webhookURL: webhook.URL,
		webhookSecret: "test-webhook-secret", mcpSecret: mcpToken}
	b := newBridge(cfg, webhook.Client(), discordSession{session, botID}, botID)
	handler := b.handler()
	mcpServer := httptest.NewServer(handler)
	defer mcpServer.Close()
	unauth := httptest.NewRecorder()
	handler.ServeHTTP(unauth, httptest.NewRequest("POST", "/mcp", strings.NewReader("{}")))
	if unauth.Code != http.StatusUnauthorized {
		t.Fatal("MCP accepted a request without authorization")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	client := mcp.NewClient(&mcp.Implementation{Name: "bridge-test"}, nil)
	clientSession, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint: mcpServer.URL + "/mcp", DisableStandaloneSSE: true,
		HTTPClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			request := r.Clone(r.Context())
			request.Header.Set("Authorization", "Bearer "+mcpToken)
			return http.DefaultTransport.RoundTrip(request)
		})},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer clientSession.Close()
	call := func(name string, args any) *mcp.CallToolResult {
		t.Helper()
		result, err := clientSession.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	readRequest := func(message *discordgo.Message, expectedThread, expectedText string) (string, requestData) {
		t.Helper()
		event := receive(t, events)
		id := event["request_id"]
		if len(event) != 2 || event["type"] != "discord.devidas.request" || len(id) != 64 || id == message.ID {
			t.Fatalf("unexpected webhook envelope: %v", event)
		}
		result := call("discord_request", requestRef{id})
		data, err := json.Marshal(result.StructuredContent)
		var request requestData
		if err != nil || json.Unmarshal(data, &request) != nil || result.IsError ||
			request.Question != expectedText || request.GuildID != message.GuildID || request.Channel != expectedThread {
			t.Fatalf("wrong request data: %s", data)
		}
		return id, request
	}
	reply := func(id string, message *discordgo.Message, thread string) {
		t.Helper()
		if call("discord_reply", replyArgs{id, "確認しました。 @everyone"}).IsError {
			t.Fatal("MCP reply failed")
		}
		got := receive(t, replies)
		if got.Thread != thread || string(got.Body["content"]) != `"確認しました。 @everyone"` ||
			string(got.Body["nonce"]) != `"`+message.ID+`"` || string(got.Body["enforce_nonce"]) != "true" ||
			string(got.Body["allowed_mentions"]) != `{"parse":[]}` || string(got.Body["flags"]) != "4" {
			t.Fatalf("unexpected Discord output: %+v", got)
		}
		if !call("discord_reply", replyArgs{id, "duplicate"}).IsError {
			t.Fatal("a second reply was accepted")
		}
	}
	assertNoOutput := func() {
		t.Helper()
		select {
		case e := <-events:
			t.Fatalf("unexpected event reached Devin: %v", e)
		case r := <-replies:
			t.Fatalf("unexpected reply reached Discord: %+v", r)
		case c := <-creates:
			t.Fatalf("unexpected Discord thread creation: %s", c)
		default:
		}
	}
	mention := "<@" + botID + "> "
	b.onMessage(ctx, gatewayMessage(17, parentID, otherUser, mention+"unauthorized", true))
	b.onMessage(ctx, gatewayMessage(18, inactiveThread, userID, mention+"not a real mention", false))
	b.onMessage(ctx, gatewayMessage(19, noWriteThread, userID, mention+"no send", true))
	b.onMessage(ctx, gatewayMessage(27, lockedThread, userID, mention+"locked thread", true))
	assertNoOutput()

	first := gatewayMessage(5, parentID, userID, mention+"確認して", true)
	b.onMessage(ctx, first)
	if created := receive(t, creates); !strings.HasSuffix(created, "/channels/"+parentID+"/messages/"+first.ID+"/threads") {
		t.Fatalf("thread created from wrong message: %s", created)
	}
	id, _ := readRequest(first, threadID, "確認して")
	if !call("discord_request", requestRef{first.ID}).IsError {
		t.Fatal("raw Discord message ID retrieved a request")
	}
	reply(id, first, threadID)

	unauthorized := gatewayMessage(20, threadID, otherUser, "unauthorized follow-up", false)
	b.onMessage(ctx, unauthorized)
	b.onMessage(ctx, gatewayMessage(21, threadID, otherUser, mention+"unauthorized mention", true))
	b.onMessage(ctx, gatewayMessage(22, inactiveThread, userID, "wrong thread", false))
	b.onMessage(ctx, gatewayMessage(23, parentID, userID, "not in a thread", false))
	botMessage := gatewayMessage(24, threadID, userID, "a bot message", false)
	botMessage.Author.Bot = true
	b.onMessage(ctx, botMessage)
	b.onMessage(ctx, first)
	assertNoOutput()

	followUp := gatewayMessage(25, threadID, userID, "追加で CI も見て", false)
	b.onMessage(ctx, followUp)
	id, request := readRequest(followUp, threadID, "追加で CI も見て")
	if !slices.Equal(request.History, []turn{{"確認して", "確認しました。 @everyone"}}) {
		t.Fatalf("same-thread follow-up history = %+v", request.History)
	}
	reply(id, followUp, threadID)

	second := gatewayMessage(26, privateThread, userID, mention+"別サーバー", true)
	second.GuildID = otherGuild
	b.onMessage(ctx, second)
	id, request = readRequest(second, privateThread, "別サーバー")
	if len(request.History) != 0 {
		t.Fatalf("another server received old history: %+v", request.History)
	}
	reply(id, second, privateThread)
	assertNoOutput()

	for i := 0; i < maxPerUser; i++ {
		b.onMessage(ctx, gatewayMessage(30+i, threadID, userID, "pending", false))
		receive(t, events)
	}
	b.onMessage(ctx, gatewayMessage(35, parentID, userID, mention+"too many requests", true))
	assertNoOutput()
}

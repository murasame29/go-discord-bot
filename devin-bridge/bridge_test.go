package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	appID     = "100000000000000001"
	guildID   = "100000000000000002"
	channelID = "100000000000000003"
	userID    = "100000000000000004"
	eventID   = "100000000000000005"
	mcpToken  = "test-only-mcp-bearer-credential-000000000000"
)

func signedRequest(t *testing.T, key ed25519.PrivateKey, payload any, now time.Time) *http.Request {
	t.Helper()
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	epoch := strconv.FormatInt(now.Unix(), 10)
	signature := ed25519.Sign(key, append([]byte(epoch), body...))
	r := httptest.NewRequest(http.MethodPost, "/discord/interactions", bytes.NewReader(body))
	r.Header.Set("X-Signature-Timestamp", epoch)
	r.Header.Set("X-Signature-Ed25519", hex.EncodeToString(signature))
	return r
}

func exampleInteraction(author, permissions string, public bool) map[string]any {
	return map[string]any{
		"type": 2, "application_id": appID, "guild_id": guildID,
		"channel_id": channelID, "id": eventID, "token": "test-interaction-token",
		"app_permissions": permissions,
		"channel":         map[string]any{"id": channelID, "type": 11},
		"member": map[string]any{
			"permissions": "274877907968",
			"user":        map[string]any{"id": author},
		},
		"data": map[string]any{
			"type": 1, "name": "devidas", "options": []map[string]any{
				{"name": "question", "value": "確認して"},
				{"name": "public", "value": public},
			},
		},
	}
}

type bearerTransport struct{}

func (bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	request := r.Clone(r.Context())
	request.Header.Set("Authorization", "Bearer "+mcpToken)
	return http.DefaultTransport.RoundTrip(request)
}

func receive[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case got := <-ch:
		return got
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for request")
		panic("unreachable")
	}
}

func TestBridgeRoundTrip(t *testing.T) {
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	events := make(chan map[string]string, 2)
	replies := make(chan map[string]json.RawMessage, 2)
	webhook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.Header.Get("X-Webhook-Secret") != "test-webhook-secret" {
			t.Error("Devin webhook method or authentication is wrong")
		}
		var event map[string]string
		if err := json.NewDecoder(r.Body).Decode(&event); err != nil {
			t.Error(err)
		}
		events <- event
		w.WriteHeader(http.StatusAccepted)
	}))
	defer webhook.Close()
	discord := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "PATCH" || r.URL.Path != "/webhooks/"+appID+"/test-interaction-token/messages/@original" {
			t.Error("reply did not target the original Discord interaction")
		}
		var reply map[string]json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&reply); err != nil {
			t.Error(err)
		}
		replies <- reply
		w.WriteHeader(http.StatusOK)
	}))
	defer discord.Close()
	cfg := config{pub, appID, map[string]bool{userID: true}, webhook.URL, "test-webhook-secret", mcpToken}
	b := newBridge(cfg, webhook.Client(), discord.URL)
	handler := b.handler()
	server := httptest.NewServer(handler)
	defer server.Close()

	in := exampleInteraction(userID, "274877907968", false)
	now := time.Now()
	ack := httptest.NewRecorder()
	handler.ServeHTTP(ack, signedRequest(t, key, in, now))
	var deferred struct {
		Type int
		Data struct{ Flags int }
	}
	if err := json.Unmarshal(ack.Body.Bytes(), &deferred); err != nil || deferred.Type != 5 || deferred.Data.Flags != ephemeral || !ack.Flushed {
		t.Fatalf("expected private deferred response, got %d %s", ack.Code, ack.Body)
	}
	event := receive(t, events)
	id := event["request_id"]
	if len(event) != 2 || event["type"] != "discord.devidas.request" || len(id) != 64 || id == eventID {
		t.Fatalf("unexpected webhook envelope: %v", event)
	}
	replay := httptest.NewRecorder()
	handler.ServeHTTP(replay, signedRequest(t, key, in, now))
	if replay.Code != http.StatusNoContent {
		t.Fatalf("replay status = %d", replay.Code)
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "bridge-test"}, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint: server.URL + "/mcp", HTTPClient: &http.Client{Transport: bearerTransport{}},
		DisableStandaloneSSE: true,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	call := func(name string, args any) *mcp.CallToolResult {
		t.Helper()
		result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	result := call("discord_request", requestRef{id})
	data, err := json.Marshal(result.StructuredContent)
	var request requestData
	if err != nil || json.Unmarshal(data, &request) != nil || result.IsError ||
		request.Question != "確認して" || request.GuildID != guildID || request.Channel != channelID || request.Public {
		t.Fatalf("wrong request data: %s", data)
	}
	if !call("discord_request", requestRef{eventID}).IsError {
		t.Fatal("raw Discord interaction ID retrieved a request")
	}
	if call("discord_reply", replyArgs{id, "確認しました。 @everyone"}).IsError {
		t.Fatal("MCP reply failed")
	}
	got := receive(t, replies)
	if string(got["content"]) != `"確認しました。 @everyone"` ||
		string(got["allowed_mentions"]) != `{"parse":[]}` || string(got["flags"]) != "4" {
		t.Fatalf("unexpected Discord message: %s", got)
	}
	if !call("discord_reply", replyArgs{id, "duplicate"}).IsError {
		t.Fatal("a second reply was accepted")
	}
	select {
	case <-events:
		t.Fatal("replay forwarded to Devin")
	case <-replies:
		t.Fatal("duplicate reply reached Discord")
	default:
	}
}

func TestRejectsInvalidIngress(t *testing.T) {
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	b := newBridge(config{publicKey: pub, appID: appID, allowed: map[string]bool{userID: true}, mcpSecret: mcpToken},
		http.DefaultClient, "")
	handler := b.handler()
	now := time.Now()
	guildOnly := exampleInteraction(userID, "274877907968", true)
	delete(guildOnly, "guild_id")
	for _, tc := range []struct {
		name     string
		request  *http.Request
		status   int
		bodyPart string
	}{
		{"Discord ping", signedRequest(t, key, map[string]int{"type": 1}, now), 200, `"type":1`},
		{"stale", signedRequest(t, key, exampleInteraction(userID, "274877907968", true), now.Add(-6*time.Minute)), 401, ""},
		{"unsigned", httptest.NewRequest("POST", "/discord/interactions", strings.NewReader("{}")), 401, ""},
		{"other user", signedRequest(t, key, exampleInteraction(guildID, "274877907968", true), now), 200, "実行は許可されていません"},
		{"thread not writable", signedRequest(t, key, exampleInteraction(userID, "3072", true), now), 200, "返信する権限がありません"},
		{"no server", signedRequest(t, key, guildOnly, now), 200, "この場所では"},
		{"MCP missing bearer", httptest.NewRequest("POST", "/mcp", strings.NewReader("{}")), 401, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, tc.request)
			if w.Code != tc.status || !strings.Contains(w.Body.String(), tc.bodyPart) {
				t.Fatalf("got %d %s", w.Code, w.Body)
			}
			if tc.status == 200 && tc.name != "Discord ping" && !strings.Contains(w.Body.String(), `"flags":64`) {
				t.Fatal("rejection must be private")
			}
		})
	}
	if len(b.requests) != 0 {
		t.Fatal("rejected events created a pending request")
	}
}

func TestHistoryIsolation(t *testing.T) {
	b := newBridge(config{}, nil, "")
	now := time.Now()
	put := func(n int, guild, channel, user string, public bool, answer string, expires time.Time) string {
		id := fmt.Sprintf("%018d", n)
		key := b.receipt(id)
		token := ""
		if answer == "" {
			token = "token"
		}
		b.requests[key] = &pending{
			data:          requestData{Question: strconv.Itoa(n), GuildID: guild, Channel: channel, Public: public},
			interactionID: id, userID: user, token: token, answer: answer, expires: expires,
		}
		return key
	}
	expires := now.Add(time.Minute)
	for i := 1; i <= 4; i++ {
		put(i, guildID, channelID, userID, false, "answer", expires)
	}
	put(5, guildID, channelID, userID, true, "public", expires)
	put(6, guildID, channelID, appID, false, "other user", expires)
	put(7, guildID, appID, userID, false, "other channel", expires)
	put(8, appID, channelID, userID, false, "other server", expires)
	put(9, guildID, channelID, userID, false, "expired", now.Add(-time.Second))
	key := put(10, guildID, channelID, userID, false, "", expires)
	put(11, guildID, channelID, userID, false, "later", expires)
	got, err := b.question(key)
	if want := []turn{{"2", "answer"}, {"3", "answer"}, {"4", "answer"}}; err != nil || !reflect.DeepEqual(got.History, want) {
		t.Fatalf("history = %v, error = %v; want %v", got, err, want)
	}
}

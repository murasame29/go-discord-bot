package main

import (
	"context"
	"errors"
	"net/http"

	"github.com/bwmarrin/discordgo"
)

type discordSession struct {
	session *discordgo.Session
	botID   string
}

func (d discordSession) channel(ctx context.Context, id string) (*discordgo.Channel, error) {
	if channel, err := d.session.State.Channel(id); err == nil {
		return channel, nil
	}
	return d.session.Channel(id, discordgo.WithContext(ctx))
}

func (d discordSession) hasPermissions(ctx context.Context, channel string, required int64) bool {
	perms, err := d.session.UserChannelPermissions(d.botID, channel, discordgo.WithContext(ctx))
	return err == nil && (perms&required == required || perms&discordgo.PermissionAdministrator != 0)
}

func (d discordSession) resolveThread(ctx context.Context, m *discordgo.Message, mentioned bool) (string, error) {
	unavailable := errors.New("Discord thread is unavailable")
	source, err := d.channel(ctx, m.ChannelID)
	if err != nil || source == nil || source.GuildID != m.GuildID {
		return "", unavailable
	}
	thread := source
	if !source.IsThread() {
		if !mentioned || (source.Type != discordgo.ChannelTypeGuildText && source.Type != discordgo.ChannelTypeGuildNews) {
			return "", unavailable
		}
		thread = m.Thread
		if thread == nil && d.hasPermissions(ctx, source.ID,
			discordgo.PermissionViewChannel|discordgo.PermissionCreatePublicThreads|discordgo.PermissionSendMessagesInThreads) {
			thread, _ = d.session.MessageThreadStart(source.ID, m.ID, "デビダス", 1440, discordgo.WithContext(ctx))
		}
		if thread == nil {
			// The thread id is the root message id; it may already exist.
			thread, _ = d.channel(ctx, m.ID)
		}
		if thread == nil || thread.ParentID != source.ID {
			return "", unavailable
		}
	}
	required := int64(discordgo.PermissionViewChannel | discordgo.PermissionSendMessagesInThreads)
	if meta := thread.ThreadMetadata; meta != nil && meta.Locked {
		if meta.Archived {
			return "", unavailable
		}
		required |= discordgo.PermissionManageThreads
	}
	if !thread.IsThread() || thread.GuildID != m.GuildID || !d.hasPermissions(ctx, thread.ParentID, required) {
		return "", unavailable
	}
	return thread.ID, nil
}

func (d discordSession) send(ctx context.Context, thread, nonce, message string) error {
	endpoint := discordgo.EndpointChannelMessages(thread)
	_, err := d.session.RequestWithBucketID(http.MethodPost, endpoint, map[string]any{
		"content":          message,
		"nonce":            nonce,
		"enforce_nonce":    true,
		"allowed_mentions": map[string]any{"parse": []string{}},
		"flags":            discordgo.MessageFlagsSuppressEmbeds,
	}, endpoint, discordgo.WithContext(ctx))
	return err
}

package discord

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"html"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"

	"git.aaronf86.tech/aaronf86/ticketbot/core"
	"git.aaronf86.tech/aaronf86/ticketbot/messages"
)

const categoryCapacity = 50

func (b *Bot) resolveCategory(ctx context.Context, guildID snowflake.ID, panelID string) (snowflake.ID, error) {
	slots, err := b.channelStore.LoadCategorySlots(ctx, panelID)
	if err != nil {
		return 0, err
	}
	if len(slots) == 0 {
		return b.categoryForPanel(ctx, panelID)
	}
	for _, sl := range slots {
		if sl.Count < categoryCapacity {
			id, err := snowflake.Parse(sl.CategoryID)
			if err != nil {
				return 0, fmt.Errorf("invalid category_id for key %q: %w", sl.Key, err)
			}
			return id, nil
		}
	}

	panelName := panelID
	if p, ok := b.svc.Panel(panelID); ok {
		panelName = p.Name
	}
	nextSlot := len(slots) + 1
	key := fmt.Sprintf("%s:%d", panelID, nextSlot)
	name := fmt.Sprintf("%s - %d", panelName, nextSlot)
	cat, err := b.client.Rest.CreateGuildChannel(guildID, discord.GuildCategoryChannelCreate{Name: name})
	if err != nil {
		return 0, fmt.Errorf("create overflow category %q: %w", name, err)
	}
	catID := cat.ID()
	if err := b.channelStore.InsertCategoryIfNotExists(ctx, key, guildID.String(), catID.String()); err != nil {
		return 0, fmt.Errorf("store overflow category: %w", err)
	}
	return catID, nil
}

func (b *Bot) categoryForPanel(ctx context.Context, panelID string) (snowflake.ID, error) {
	fallback := b.cfg.CategoryFallbackKeys
	if len(fallback) == 0 {
		fallback = []string{"default"}
	}
	keys := append([]string{panelID}, fallback...)
	for _, key := range keys {
		catID, err := b.channelStore.GetServerConfig(ctx, key)
		if err != nil {
			continue
		}
		id, err := snowflake.Parse(catID)
		if err != nil {
			return 0, fmt.Errorf("invalid category_id in server config for key %q: %w", key, err)
		}
		return id, nil
	}
	return 0, fmt.Errorf("no category configured for panel %q (tried %v)", panelID, keys)
}

func (b *Bot) openChannel(ctx context.Context, guildID snowflake.ID, panelID string, ticket *core.Ticket, name string) (snowflake.ID, error) {
	if name == "" {
		name = fmt.Sprintf("ticket-%d", ticket.ID)
	}
	if p, ok := b.svc.Panel(panelID); ok && p.Thread {
		return b.openThread(ctx, panelID, name, ticket)
	}

	categoryID, err := b.resolveCategory(ctx, guildID, panelID)
	if err != nil {
		return 0, err
	}

	ch, err := b.client.Rest.CreateGuildChannel(guildID, discord.GuildTextChannelCreate{
		Name:     name,
		Topic:    fmt.Sprintf("%d", ticket.ID),
		ParentID: categoryID,
	})
	if err != nil {
		return 0, fmt.Errorf("create channel: %w", err)
	}
	channelID := ch.ID()

	if err := b.channelStore.SetChannelTicket(ctx, channelID.String(), int64(ticket.ID), categoryID.String()); err != nil {
		return channelID, fmt.Errorf("store channel mapping: %w", err)
	}
	return channelID, nil
}

// threadAutoArchive is how long a ticket thread sits idle before Discord
// archives it. Any message (the bot's included) brings it back.
const threadAutoArchive = discord.AutoArchiveDuration1w

// openThread opens a ticket as a private thread in the panel's parent
// channel. Only the bot is in it to begin with; members are added with
// AddUserToChannel.
func (b *Bot) openThread(ctx context.Context, panelID, name string, ticket *core.Ticket) (snowflake.ID, error) {
	raw, err := b.channelStore.GetServerConfig(ctx, panelID)
	if err != nil {
		return 0, fmt.Errorf("no parent channel configured for thread panel %q: %w", panelID, err)
	}
	parentID, err := snowflake.Parse(raw)
	if err != nil {
		return 0, fmt.Errorf("invalid parent channel for thread panel %q: %w", panelID, err)
	}
	invitable := false // members can't pull others in; staff use /add-user
	th, err := b.client.Rest.CreateThread(parentID, discord.GuildPrivateThreadCreate{
		Name:                name,
		AutoArchiveDuration: threadAutoArchive,
		Invitable:           &invitable,
	})
	if err != nil {
		return 0, fmt.Errorf("create thread: %w", err)
	}
	b.threads.Store(th.ID(), true)
	// The parent goes where a channel ticket stores its category, so the
	// ticket's place is still on record.
	if err := b.channelStore.SetChannelTicket(ctx, th.ID().String(), int64(ticket.ID), parentID.String()); err != nil {
		return th.ID(), fmt.Errorf("store thread mapping: %w", err)
	}
	return th.ID(), nil
}

// IsThread reports whether a ticket lives in a thread rather than a channel.
func (b *Bot) IsThread(channelID snowflake.ID) (bool, error) {
	if v, ok := b.threads.Load(channelID); ok {
		return v.(bool), nil
	}
	ch, err := b.client.Rest.GetChannel(channelID)
	if err != nil {
		return false, err
	}
	_, thread := ch.(discord.GuildThread)
	b.threads.Store(channelID, thread)
	return thread, nil
}

func (b *Bot) removeChannel(ctx context.Context, channelID snowflake.ID) {
	_ = b.channelStore.DeleteChannel(ctx, channelID.String())
	if b.keepThread(channelID) {
		b.threads.Delete(channelID)
		return
	}
	if err := b.client.Rest.DeleteChannel(channelID); err != nil {
		slog.Error("failed to delete ticket channel", "channel", channelID, "err", err)
	}
	b.threads.Delete(channelID)
}

// keepThread archives and locks a closed thread ticket, renaming it with
// ClosedThreadName, so it stays as a record. It reports false for a
// channel, or a thread it couldn't keep, which is then deleted.
func (b *Bot) keepThread(channelID snowflake.ID) bool {
	ch, err := b.client.Rest.GetChannel(channelID)
	if err != nil {
		return false
	}
	th, ok := ch.(discord.GuildThread)
	if !ok {
		return false
	}
	yes := true
	update := discord.GuildThreadUpdate{Archived: &yes, Locked: &yes}
	if b.closedThreadName != nil {
		if name := b.closedThreadName(th.Name()); name != "" && name != th.Name() {
			update.Name = &name
		}
	}
	if _, err := b.client.Rest.UpdateChannel(channelID, update); err != nil {
		slog.Error("failed to archive ticket thread; deleting it", "channel", channelID, "err", err)
		return false
	}
	return true
}

func (b *Bot) archiveAndClose(channelID snowflake.ID, ticket *core.Ticket, panelName string) {
	b.teardown(channelID, ticket, panelName, false)
}

// teardown saves a closed ticket's transcript, DMs it if the panel says so,
// then removes the channel (or keeps a thread as a record). resumed is a
// teardown that was interrupted before: a failed transcript isn't announced
// in the channel again. A ticket already being torn down is left to that.
func (b *Bot) teardown(channelID snowflake.ID, ticket *core.Ticket, panelName string, resumed bool) {
	if _, busy := b.tearingDown.LoadOrStore(ticket.ID, struct{}{}); busy {
		return
	}
	b.closing.Add(1)
	go func() {
		defer b.closing.Done()
		defer b.tearingDown.Delete(ticket.ID)
		ctx := context.Background()

		htmlBytes, err := b.buildTranscriptRetry(ctx, channelID, ticket, panelName)
		if err == nil {
			err = b.channelStore.UpsertTranscript(ctx, int64(ticket.ID), string(htmlBytes))
		}
		if err != nil {
			slog.Error("transcript failed; keeping ticket channel", "ticket", ticket.ID, "channel", channelID, "err", err)
			if !resumed {
				_ = b.Post(channelID, &discord.MessageCreate{
					Content: b.Msgs().Ticket.TranscriptFailed,
				})
			}
			return
		}

		if panel, _ := b.svc.Panel(ticket.PanelID); panel == nil || panel.DMTranscript {
			b.dmTranscriptToUsers(ctx, ticket, htmlBytes, panelName)
		}

		b.removeChannel(ctx, channelID)
	}()
}

// resumeTeardowns finishes the teardowns of closed tickets whose channels
// are still on record, such as those cut short by the bot stopping.
func (b *Bot) resumeTeardowns(ctx context.Context) {
	lister, ok := b.channelStore.(ClosedChannelLister)
	if !ok {
		return
	}
	left, err := lister.ListClosedTicketChannels(ctx)
	if err != nil {
		slog.Warn("resume teardowns: list closed tickets", "err", err)
		return
	}
	for _, c := range left {
		channelID, err := snowflake.Parse(c.ChannelID)
		if err != nil {
			continue
		}
		ticket, panelName := b.ticketAndPanel(ctx, core.TicketID(c.TicketID))
		slog.Info("resume teardown", "ticket", c.TicketID, "channel", c.ChannelID)
		b.teardown(channelID, ticket, panelName, true)
	}
}

// finishTeardown carries on the teardown of a ticket found closed in
// channelID, if it isn't already under way.
func (b *Bot) finishTeardown(ctx context.Context, ticketID core.TicketID, channelID snowflake.ID) {
	ticket, panelName := b.ticketAndPanel(ctx, ticketID)
	b.teardown(channelID, ticket, panelName, true)
}

func (b *Bot) buildTranscriptRetry(ctx context.Context, channelID snowflake.ID, ticket *core.Ticket, panelName string) ([]byte, error) {
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Duration(attempt) * 2 * time.Second)
		}
		var out []byte
		if out, err = b.buildTranscript(ctx, channelID, ticket, panelName); err == nil {
			return out, nil
		}
		slog.Warn("build transcript failed", "ticket", ticket.ID, "attempt", attempt+1, "err", err)
	}
	return nil, err
}

func (b *Bot) buildTranscript(_ context.Context, channelID snowflake.ID, ticket *core.Ticket, panelName string) ([]byte, error) {
	const batch = 100
	var pages [][]discord.Message
	page := b.client.Rest.GetMessagesPage(channelID, 0, batch)
	for page.Next() {
		pages = append(pages, page.Items)
	}
	if page.Err != nil && !errors.Is(page.Err, rest.ErrNoMorePages) {
		return nil, page.Err
	}

	var body strings.Builder
	var msgCount int
	for i := len(pages) - 1; i >= 0; i-- {
		p := pages[i]
		for j := len(p) - 1; j >= 0; j-- {
			writeTranscriptMessage(&body, &p[j])
			msgCount++
		}
	}

	return renderTranscriptHTML(ticket, panelName, msgCount, body.String()), nil
}

func (b *Bot) dmTranscriptToUsers(_ context.Context, ticket *core.Ticket, htmlBytes []byte, panelName string) {
	msgs := b.Msgs()
	var tmplMsg string
	if msgs != nil {
		tmplMsg = messages.Format(msgs.Ticket.TranscriptDM, "panel", panelName)
	}

	fileName := fmt.Sprintf("transcript-%d.html", ticket.ID)

	var wg sync.WaitGroup
	for _, userID := range ticket.Users {
		uid, err := snowflake.Parse(userID)
		if err != nil {
			continue
		}
		wg.Add(1)
		go func(uid snowflake.ID, userID string) {
			defer wg.Done()
			dm, err := b.client.Rest.CreateDMChannel(uid)
			if err != nil {
				slog.Warn("could not open DM for transcript", "user", userID, "err", err)
				return
			}
			f := discord.NewFile(fileName, "", bytes.NewReader(htmlBytes))
			if _, err := b.client.Rest.CreateMessage(dm.ID(), discord.MessageCreate{
				Content: tmplMsg,
			}.WithFiles(f)); err != nil {
				slog.Warn("could not send transcript DM", "user", userID, "err", err)
			}
		}(uid, userID)
	}
	wg.Wait()
}

func writeTranscriptMessage(sb *strings.Builder, m *discord.Message) {
	initials := "?"
	if m.Author.Username != "" {
		initials = strings.ToUpper(string([]rune(m.Author.Username)[:1]))
	}
	ts := m.CreatedAt.Format("2006-01-02 15:04")
	fmt.Fprintf(sb,
		`<div class="msg"><div class="avatar">%s</div><div class="body"><div class="header"><span class="author">%s</span><span class="ts">%s</span></div><div class="content">%s</div></div></div>`,
		html.EscapeString(initials),
		html.EscapeString(m.Author.Username),
		html.EscapeString(ts),
		html.EscapeString(m.Content),
	)
}

func renderTranscriptHTML(ticket *core.Ticket, panelName string, msgCount int, body string) []byte {
	var sb strings.Builder
	sb.WriteString(`<!DOCTYPE html>
<html lang="en">
<head><meta charset="UTF-8"><title>Transcript</title>
<style>
*{box-sizing:border-box;margin:0;padding:0}
body{background:#1e2124;color:#dcddde;font-family:"Helvetica Neue",Helvetica,Arial,sans-serif;font-size:14px;line-height:1.5;padding:24px}
h1{font-size:20px;color:#fff;margin-bottom:4px}
.meta{color:#72767d;font-size:12px;margin-bottom:24px}
.msg{display:flex;gap:12px;padding:4px 0;margin-bottom:2px}
.msg:hover{background:#2f3136;border-radius:4px}
.avatar{width:40px;height:40px;border-radius:50%;background:#36393f;flex-shrink:0;display:flex;align-items:center;justify-content:center;color:#72767d;font-size:16px;font-weight:700}
.body{flex:1;min-width:0}
.header{display:flex;align-items:baseline;gap:8px;margin-bottom:2px}
.author{color:#fff;font-weight:600}
.ts{color:#72767d;font-size:11px}
.content{color:#dcddde;word-break:break-word;white-space:pre-wrap}
</style></head><body>`)

	fmt.Fprintf(&sb, "<h1>%s Ticket</h1>\n", html.EscapeString(panelName))
	fmt.Fprintf(&sb, `<div class="meta">Ticket ID: %d &nbsp;·&nbsp; Opened: %s &nbsp;·&nbsp; Messages: %d</div>`,
		ticket.ID,
		ticket.CreatedAt.Format("2006-01-02 15:04 UTC"),
		msgCount,
	)
	sb.WriteString(body)
	sb.WriteString("</body></html>")
	return []byte(sb.String())
}

// addUserToChannel lets a user into a ticket: a permission overwrite on a
// channel, membership of a thread.
func (b *Bot) addUserToChannel(channelID, userID snowflake.ID) error {
	thread, err := b.IsThread(channelID)
	if err != nil {
		return err
	}
	if thread {
		return b.client.Rest.AddThreadMember(channelID, userID)
	}
	allow := discord.PermissionViewChannel | discord.PermissionSendMessages | discord.PermissionReadMessageHistory
	return b.client.Rest.UpdatePermissionOverwrite(channelID, userID, discord.MemberPermissionOverwriteUpdate{
		Allow: &allow,
	})
}

func (b *Bot) AddUserToChannel(channelID, userID snowflake.ID) error {
	return b.addUserToChannel(channelID, userID)
}

func (b *Bot) removeUserFromChannel(channelID, userID snowflake.ID) error {
	thread, err := b.IsThread(channelID)
	if err != nil {
		return err
	}
	if thread {
		return b.client.Rest.RemoveThreadMember(channelID, userID)
	}
	return b.client.Rest.DeletePermissionOverwrite(channelID, userID)
}

func (b *Bot) ticketFromChannel(ctx context.Context, channelID snowflake.ID) (core.TicketID, error) {
	id, err := b.channelStore.GetTicketByChannel(ctx, channelID.String())
	if errors.Is(err, core.ErrNotFound) {
		return 0, ErrNoTicket
	}
	if err != nil {
		return 0, fmt.Errorf("look up ticket for channel %s: %w", channelID, err)
	}
	return core.TicketID(id), nil
}

// ErrNoTicket means a channel holds no open ticket: it never did, or its
// ticket was closed.
var ErrNoTicket = errors.New("no ticket for this channel")

// NoTicketMsg is the reply for a ticket action used in ch, where looking up
// its ticket failed with err. A closed ticket's kept thread gets
// TicketClosed, any other channel NotATicket; any other error is logged and
// gets Internal, as it isn't the user's doing.
func (b *Bot) NoTicketMsg(ch discord.Channel, err error) string {
	msgs := b.Msgs()
	if !errors.Is(err, ErrNoTicket) {
		var id snowflake.ID
		if ch != nil {
			id = ch.ID()
		}
		slog.Error("ticket lookup failed", "channel", id, "err", err)
		return msgs.Errors.Internal
	}
	if th, ok := ch.(discord.GuildThread); ok && (th.ThreadMetadata.Archived || th.ThreadMetadata.Locked) {
		return msgs.Ticket.TicketClosed
	}
	return msgs.Ticket.NotATicket
}

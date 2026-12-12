// Package matrixio is roomd's only contact with Matrix: one mautrix client per
// bot (roomd's own device/token for that account, never the Hermes gateway's)
// for sending and for its own /sync loop (Listen), which turns room events
// into Messages and accepts the user's invites. Every bot syncs its own rooms,
// so an event arrives once per bot in the room. With encryption enabled
// (EnableEncryption), each client also holds an Olm device: encrypted events
// are decrypted before they become Messages, and messages and images to an
// encrypted room are encrypted.
package matrixio

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"time"

	"github.com/ziliding/hermes-roomd/internal/media"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/crypto/attachment"
	"maunium.net/go/mautrix/crypto/cryptohelper"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

// Message is a room text message. Sender always comes from the event.
type Message struct {
	RoomID        string
	EventID       string
	Sender        string
	Body          string
	FormattedBody string
	Mentions      []string // m.mentions.user_ids
	TS            int64    // origin_server_ts, ms
	// Control marks roomd's own status notices (e.g. the /reset
	// acknowledgement). They are never recorded as conversation.
	Control bool
	// Image is set for an m.image; Body is then its caption ("" for none).
	Image *ImageRef
	// Reaction is set for an m.reaction (an annotation); Body is then "".
	Reaction *Reaction
}

// Reaction is an m.reaction's annotation: Key on the event Target.
type Reaction struct {
	Target string // the event reacted to
	Key    string // the emoji (or text) as sent
}

// ImageRef is an image message's media.
type ImageRef struct {
	URL  string // mxc://…
	MIME string // from info.mimetype ("" when the sender gave none)
	Name string // file name
	Size int    // from info.size (0 when unknown)
	// Key is the decryption info (JSON) of an image from an encrypted room,
	// whose URL then holds ciphertext; "" for an unencrypted image.
	Key string
}

// ControlKey is the custom content key roomd puts on its own status notices,
// so the sync loops can tell them apart from bot speech even when bots post
// replies as m.notice too.
const ControlKey = "roomd.control"

// Sender posts as one bot.
type Sender struct {
	cli     *mautrix.Client
	msgType event.MessageType
	crypto  *cryptohelper.CryptoHelper // set by EnableEncryption; nil while encryption is off
}

// NewSender creates the bot's client and verifies the token belongs to mxid.
func NewSender(ctx context.Context, homeserver, mxid, token, msgType string) (*Sender, error) {
	cli, err := mautrix.NewClient(homeserver, id.UserID(mxid), token)
	if err != nil {
		return nil, err
	}
	who, err := cli.Whoami(ctx)
	if err != nil {
		return nil, fmt.Errorf("whoami for %s: %w", mxid, err)
	}
	if string(who.UserID) != mxid {
		return nil, fmt.Errorf("token for %s belongs to %s", mxid, who.UserID)
	}
	cli.DeviceID = who.DeviceID
	return &Sender{cli: cli, msgType: event.MessageType(msgType)}, nil
}

// Send posts text as a plain message with an empty m.mentions, so a reply
// never pings anyone. It returns the new event id.
func (s *Sender) Send(ctx context.Context, roomID, text string) (string, error) {
	resp, err := s.cli.SendMessageEvent(ctx, id.RoomID(roomID), event.EventMessage, &event.MessageEventContent{
		MsgType:  s.msgType,
		Body:     text,
		Mentions: &event.Mentions{},
	})
	if err != nil {
		return "", err
	}
	return string(resp.EventID), nil
}

// SendReply posts text like Send, as a Matrix reply (m.in_reply_to) to the
// event inReplyTo.
func (s *Sender) SendReply(ctx context.Context, roomID, text, inReplyTo string) (string, error) {
	resp, err := s.cli.SendMessageEvent(ctx, id.RoomID(roomID), event.EventMessage, &event.MessageEventContent{
		MsgType:   s.msgType,
		Body:      text,
		Mentions:  &event.Mentions{},
		RelatesTo: &event.RelatesTo{InReplyTo: &event.InReplyTo{EventID: id.EventID(inReplyTo)}},
	})
	if err != nil {
		return "", err
	}
	return string(resp.EventID), nil
}

// SendImage uploads img to the homeserver's media repository as this bot
// and posts it as an m.image (a reply to inReplyTo when that is set). For an
// encrypted room the file is encrypted before upload and posted as file
// (key and URL) in place of url.
func (s *Sender) SendImage(ctx context.Context, roomID string, img media.Image, inReplyTo string) (string, error) {
	encrypted, err := s.encryptedRoom(ctx, id.RoomID(roomID))
	if err != nil {
		return "", err
	}
	data, mime := img.Data, img.MIME
	var file *attachment.EncryptedFile
	if encrypted {
		file = attachment.NewEncryptedFile()
		data, mime = bytes.Clone(img.Data), "application/octet-stream"
		file.EncryptInPlace(data)
	}
	up, err := s.cli.UploadBytesWithName(ctx, data, mime, img.Filename())
	if err != nil {
		return "", fmt.Errorf("uploading image: %w", err)
	}
	content := &event.MessageEventContent{
		MsgType:  event.MsgImage,
		Body:     img.Body(),
		FileName: img.Filename(),
		Info:     &event.FileInfo{MimeType: img.MIME, Size: len(img.Data), Width: img.Width, Height: img.Height},
		Mentions: &event.Mentions{},
	}
	if file != nil {
		content.File = &event.EncryptedFileInfo{EncryptedFile: *file, URL: up.ContentURI.CUString()}
	} else {
		content.URL = up.ContentURI.CUString()
	}
	if inReplyTo != "" {
		content.RelatesTo = &event.RelatesTo{InReplyTo: &event.InReplyTo{EventID: id.EventID(inReplyTo)}}
	}
	resp, err := s.cli.SendMessageEvent(ctx, id.RoomID(roomID), event.EventMessage, content)
	if err != nil {
		return "", err
	}
	return string(resp.EventID), nil
}

// Download fetches an mxc:// URI as this bot, refusing more than maxBytes.
// A non-empty key (ImageRef.Key) decrypts an encrypted room's file.
func (s *Sender) Download(ctx context.Context, mxc, key string, maxBytes int64) ([]byte, error) {
	uri, err := id.ParseContentURI(mxc)
	if err != nil {
		return nil, err
	}
	resp, err := s.cli.Download(ctx, uri)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("media larger than %d bytes", maxBytes)
	}
	if key != "" {
		return decryptMedia(data, key)
	}
	return data, nil
}

// React annotates eventID with key (an m.reaction).
func (s *Sender) React(ctx context.Context, roomID, eventID, key string) error {
	_, err := s.cli.SendReaction(ctx, id.RoomID(roomID), id.EventID(eventID), key)
	return err
}

// Typing shows (or clears) this bot as typing in the room for up to timeout.
func (s *Sender) Typing(ctx context.Context, roomID string, typing bool, timeout time.Duration) error {
	_, err := s.cli.UserTyping(ctx, id.RoomID(roomID), typing, timeout)
	return err
}

// SendNotice posts roomd's own status text (not bot speech) as an m.notice
// tagged with ControlKey, so the sync loops drop its echo instead of recording
// it as something this bot said.
func (s *Sender) SendNotice(ctx context.Context, roomID, text string) (string, error) {
	resp, err := s.cli.SendMessageEvent(ctx, id.RoomID(roomID), event.EventMessage, map[string]any{
		"msgtype":    event.MsgNotice,
		"body":       text,
		"m.mentions": map[string]any{},
		ControlKey:   true,
	})
	if err != nil {
		return "", err
	}
	return string(resp.EventID), nil
}

// inviterOf returns who sent the invite of user among invite state events.
func inviterOf(events []*event.Event, user string) string {
	for _, e := range events {
		if e.Type == event.StateMember && e.StateKey != nil && *e.StateKey == user && e.Content.Raw["membership"] == "invite" {
			return e.Sender.String()
		}
	}
	return ""
}

// CheckRooms returns the rooms the bot s has not joined (Listen joins one
// when the user invites the bot to it) and readies the joined ones
// (prepareRoom): it fails if a joined room is end-to-end encrypted while the
// bot's encryption is off.
func CheckRooms(ctx context.Context, s *Sender, rooms []string) (notJoined []string, err error) {
	joined, err := s.cli.JoinedRooms(ctx)
	if err != nil {
		return nil, fmt.Errorf("listing the rooms %s has joined: %w", s.cli.UserID, err)
	}
	in := map[id.RoomID]bool{}
	for _, r := range joined.JoinedRooms {
		in[r] = true
	}
	var errs []error
	for _, r := range rooms {
		if !in[id.RoomID(r)] {
			notJoined = append(notJoined, r)
			continue
		}
		errs = append(errs, prepareRoom(ctx, s, id.RoomID(r)))
	}
	return notJoined, errors.Join(errs...)
}

// Listen syncs as the bot s, filtered to rooms, and calls handle for every
// text or image message and every reaction sent after startAt, decrypted
// first when it arrives encrypted. Edits (m.replace) and other msgtypes are
// dropped. It accepts an invite to one of rooms that inviter sent, as soon as
// a sync delivers it; invites from anyone else, and to other rooms, are left
// alone. A failed sync is retried with a growing delay, from where it left
// off. It blocks until ctx is done.
func Listen(ctx context.Context, s *Sender, rooms []string, startAt time.Time, inviter string, log *slog.Logger, handle func(Message)) {
	cli := s.cli
	want := map[id.RoomID]bool{}
	roomIDs := make([]id.RoomID, 0, len(rooms))
	for _, r := range rooms {
		want[id.RoomID(r)] = true
		roomIDs = append(roomIDs, id.RoomID(r))
	}
	// NewClient's syncer, which EnableEncryption has hooked decryption into.
	syncer := cli.Syncer.(*mautrix.DefaultSyncer)
	types := []event.Type{event.EventMessage, event.EventReaction, event.EventEncrypted}
	if s.crypto != nil {
		// The state store follows these to know who receives room keys.
		types = append(types, event.StateMember, event.StateEncryption, event.StateHistoryVisibility)
	}
	syncer.FilterJSON = &mautrix.Filter{
		Room: &mautrix.RoomFilter{
			Rooms:    roomIDs,
			Timeline: &mautrix.FilterPart{Types: types, Limit: 50},
		},
		Presence:    &mautrix.FilterPart{NotTypes: []event.Type{{Type: "*"}}},
		AccountData: &mautrix.FilterPart{NotTypes: []event.Type{{Type: "*"}}},
	}
	// Backlog from before startup (the first /sync returns recent history) is
	// dropped by timestamp rather than DontProcessOldEvents, which only acts
	// on join events this timeline filter excludes.
	startMS := startAt.UnixMilli()
	syncer.OnEventType(event.EventMessage, func(_ context.Context, evt *event.Event) {
		l := log.With("room", evt.RoomID, "sender", evt.Sender, "event", evt.ID)
		switch {
		case !want[evt.RoomID]:
			l.Debug("drop: room not in config")
			return
		case evt.Timestamp < startMS:
			l.Debug("drop: sent before startup")
			return
		}
		msg, ok := toMessage(evt)
		if !ok {
			l.Debug("drop: edit or non-text message")
			return
		}
		l.Debug("received", "chars", len(msg.Body))
		handle(msg)
	})
	syncer.OnEventType(event.EventReaction, func(_ context.Context, evt *event.Event) {
		if !want[evt.RoomID] || evt.Timestamp < startMS {
			return
		}
		msg, ok := toReaction(evt)
		if !ok {
			return
		}
		log.Debug("reaction received", "room", evt.RoomID, "sender", evt.Sender, "event", evt.ID, "key", msg.Reaction.Key)
		handle(msg)
	})
	syncer.OnSync(func(ctx context.Context, resp *mautrix.RespSync, since string) bool {
		log.Debug("sync", "joined_rooms", len(resp.Rooms.Join), "invited_rooms", len(resp.Rooms.Invite), "initial", since == "")
		for r, inv := range resp.Rooms.Invite {
			if want[r] {
				acceptInvite(ctx, s, r, inv, inviter, log)
			}
		}
		return true
	})
	if s.crypto == nil {
		syncer.OnEventType(event.EventEncrypted, func(_ context.Context, evt *event.Event) {
			if want[evt.RoomID] && evt.Timestamp >= startMS {
				log.Warn("ignoring an encrypted message: encryption is off in roomd.yaml (encryption.enabled)",
					"room", evt.RoomID, "sender", evt.Sender)
			}
		})
		// A fresh in-memory sync store each start: no persisted since-token,
		// so the first /sync returns a backlog that startAt filters out.
		// With encryption the since-token persists (EnableEncryption), and
		// startAt filters what arrived while roomd was down.
		cli.Store = mautrix.NewMemorySyncStore()
	}
	log.Info("matrix sync starting", "as", cli.UserID, "rooms", len(rooms))
	if s.crypto != nil {
		acceptPendingInvites(ctx, s, roomIDs, inviter, log)
	}
	delay := retryMin
	for {
		began := time.Now()
		err := cli.SyncWithContext(ctx)
		if ctx.Err() != nil {
			return
		}
		if time.Since(began) > retryMax {
			delay = retryMin // it ran a good while: this failure is a fresh one
		}
		log.Error("matrix sync stopped; retrying", "as", cli.UserID, "in", delay, "err", err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		delay = min(2*delay, retryMax)
	}
}

// Delays between restarts of a failed sync loop.
var retryMin, retryMax = 10 * time.Second, 5 * time.Minute

// acceptPendingInvites accepts inviter's invites to rooms that are still
// pending from before this start. With encryption the since-token persists,
// so the loop's syncs carry only invites sent after the last run; one sync
// without a token, filtered down to the invites of rooms, lists the rest.
func acceptPendingInvites(ctx context.Context, s *Sender, rooms []id.RoomID, inviter string, log *slog.Logger) {
	none := &mautrix.FilterPart{NotTypes: []event.Type{{Type: "*"}}}
	filter, err := json.Marshal(&mautrix.Filter{
		Room:        &mautrix.RoomFilter{Rooms: rooms, Timeline: none, State: none, Ephemeral: none, AccountData: none},
		Presence:    none,
		AccountData: none,
	})
	if err != nil {
		log.Error("listing pending invites", "err", err)
		return
	}
	resp, err := s.cli.FullSyncRequest(ctx, mautrix.ReqSync{FilterID: string(filter)})
	if err != nil {
		log.Warn("listing pending invites; the user's invites sent before this start wait for the next one", "err", err)
		return
	}
	for r, inv := range resp.Rooms.Invite {
		acceptInvite(ctx, s, r, inv, inviter, log)
	}
}

// acceptInvite joins room if inviter sent the bot's invite to it, then
// readies it (prepareRoom), logging an error when the room is unusable.
func acceptInvite(ctx context.Context, s *Sender, room id.RoomID, inv *mautrix.SyncInvitedRoom, inviter string, log *slog.Logger) {
	cli := s.cli
	l := log.With("as", cli.UserID, "room", room)
	if from := inviterOf(inv.State.Events, cli.UserID.String()); from != inviter {
		l.Warn("ignoring an invite: only the configured user's invites are accepted", "from", from)
		return
	}
	if _, err := cli.JoinRoomByID(ctx, room); err != nil {
		l.Error("accepting the user's invite", "err", err)
		return
	}
	l.Info("accepted the user's invite")
	if err := prepareRoom(ctx, s, room); err != nil {
		l.Error("joined room is unusable", "err", err)
	}
}

// toReaction reads an m.reaction annotation.
func toReaction(evt *event.Event) (Message, bool) {
	c := evt.Content.AsReaction()
	if c == nil || c.RelatesTo.Type != event.RelAnnotation || c.RelatesTo.EventID == "" || c.RelatesTo.Key == "" {
		return Message{}, false
	}
	return Message{
		RoomID:   string(evt.RoomID),
		EventID:  string(evt.ID),
		Sender:   string(evt.Sender),
		TS:       evt.Timestamp,
		Reaction: &Reaction{Target: string(c.RelatesTo.EventID), Key: c.RelatesTo.Key},
	}, true
}

func toMessage(evt *event.Event) (Message, bool) {
	c := evt.Content.AsMessage()
	if c == nil {
		return Message{}, false
	}
	if c.RelatesTo != nil && c.RelatesTo.GetReplaceID() != "" {
		return Message{}, false // edit
	}
	var img *ImageRef
	switch c.MsgType {
	case event.MsgText, event.MsgNotice, event.MsgEmote:
	case event.MsgImage:
		img = &ImageRef{URL: string(c.URL), Name: c.FileName}
		if c.URL == "" && c.File != nil { // from an encrypted room
			key, err := json.Marshal(c.File.EncryptedFile)
			if err != nil {
				return Message{}, false
			}
			img.URL, img.Key = string(c.File.URL), string(key)
		}
		if img.URL == "" {
			return Message{}, false
		}
		if c.Info != nil {
			img.MIME, img.Size = c.Info.MimeType, c.Info.Size
		}
	default:
		return Message{}, false
	}
	m := Message{
		RoomID:  string(evt.RoomID),
		EventID: string(evt.ID),
		Sender:  string(evt.Sender),
		Body:    c.Body,
		TS:      evt.Timestamp,
	}
	if v, ok := evt.Content.Raw[ControlKey].(bool); ok && v {
		m.Control = true
	}
	if img != nil {
		// Without a caption, body is the file name (older clients); with one,
		// the file name is in filename and body is the caption.
		if img.Name == "" {
			img.Name = c.Body
		}
		if c.Body == img.Name {
			m.Body = ""
		}
		m.Image = img
	}
	if c.Format == event.FormatHTML {
		m.FormattedBody = c.FormattedBody
	}
	if c.Mentions != nil {
		for _, u := range c.Mentions.UserIDs {
			m.Mentions = append(m.Mentions, string(u))
		}
	}
	return m, true
}

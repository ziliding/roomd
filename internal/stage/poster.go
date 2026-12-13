package stage

import (
	"context"
	"errors"
	"time"

	"github.com/ziliding/hermes-roomd/internal/media"
)

// ErrNoImages is what a Poster returns for images: desk rooms carry text.
var ErrNoImages = errors.New("desk rooms carry no images")

// Poster posts into desk rooms as one bot (it implements room.Poster). It
// publishes each post to the hub as an event and returns the event id it
// generated; it never waits for a client.
type Poster struct {
	Hub   *Hub
	Agent string           // the agent key, as events name it
	Now   func() time.Time // nil: time.Now
}

func (p *Poster) now() int64 {
	if p.Now != nil {
		return p.Now().UnixMilli()
	}
	return time.Now().UnixMilli()
}

// Send publishes a message event.
func (p *Poster) Send(_ context.Context, roomID, text string) (string, error) {
	return p.message(roomID, text, nil)
}

// SendReply publishes a message event whose reply_to is inReplyTo.
func (p *Poster) SendReply(_ context.Context, roomID, text, inReplyTo string) (string, error) {
	return p.message(roomID, text, &inReplyTo)
}

func (p *Poster) message(roomID, text string, replyTo *string) (string, error) {
	id, err := NewEventID()
	if err != nil {
		return "", err
	}
	p.Hub.Publish(roomID, "message", messageEvent{ID: id, Agent: p.Agent, Text: text, ReplyTo: replyTo, TS: p.now(), Room: roomID})
	return id, nil
}

// SendImage returns ErrNoImages.
func (p *Poster) SendImage(context.Context, string, media.Image, string) (string, error) {
	return "", ErrNoImages
}

// SendNotice publishes a notice event.
func (p *Poster) SendNotice(_ context.Context, roomID, text string) (string, error) {
	id, err := NewEventID()
	if err != nil {
		return "", err
	}
	p.Hub.Publish(roomID, "notice", noticeEvent{ID: id, Agent: p.Agent, Text: text, TS: p.now(), Room: roomID})
	return id, nil
}

// React publishes a reaction event.
func (p *Poster) React(_ context.Context, roomID, eventID, key string) error {
	p.Hub.Publish(roomID, "reaction", reactionEvent{Agent: p.Agent, Target: eventID, Key: key, Room: roomID})
	return nil
}

// Typing publishes a typing event. The orchestrator repeats it while a
// run lasts, so the timeout is not sent.
func (p *Poster) Typing(_ context.Context, roomID string, typing bool, _ time.Duration) error {
	p.Hub.Publish(roomID, "typing", typingEvent{Agent: p.Agent, On: typing, Room: roomID})
	return nil
}

// Download returns ErrNoImages: clients cannot post images.
func (p *Poster) Download(context.Context, string, string, int64) ([]byte, error) {
	return nil, ErrNoImages
}

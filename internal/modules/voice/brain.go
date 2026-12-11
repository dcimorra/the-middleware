package voice

import (
	"context"
	"errors"
	"time"

	"github.com/dcimorra/the-middleware/internal/chat"
)

// Brain is the house's conversations as the speakers reach them: the
// panel's conversations of this node's sites and of the house, the same
// ones the panel lists, so what was said to a speaker is read and
// continued there.
type Brain struct {
	Chat *chat.Manager
	// Domains are this node's sites.
	Domains func() []string
}

func house(domain string) string {
	if domain == "" {
		return chat.Middleware
	}
	return domain
}

var errNoChat = errors.New("the conversations are not running in this process")

// Sites implements voice.Brain.
func (b *Brain) Sites() []string {
	if b.Domains == nil {
		return nil
	}
	return b.Domains()
}

// Open implements voice.Brain.
func (b *Brain) Open(domain string) (string, error) {
	if b.Chat == nil {
		return "", errNoChat
	}
	return b.Chat.Create(house(domain), chat.CreateOptions{Origin: chat.OriginPanel})
}

// Latest implements voice.Brain: the panel's conversation of domain last
// talked in, or a new one.
func (b *Brain) Latest(domain string) (string, error) {
	if b.Chat == nil {
		return "", errNoChat
	}
	for _, s := range b.Chat.List(house(domain)) {
		if s.Origin == chat.OriginPanel && s.Domain == "" {
			return s.Name, nil
		}
	}
	return b.Open(domain)
}

// Send implements voice.Brain. A message that comes while a turn runs is
// queued for when it ends, as the panel's are.
func (b *Brain) Send(name, text, note string) error {
	if b.Chat == nil {
		return errNoChat
	}
	_, err := b.Chat.SendWith(name, text, chat.SendOptions{Note: note, Queue: true})
	if errors.Is(err, chat.ErrQueued) {
		return nil
	}
	return err
}

// Wait implements voice.Brain.
func (b *Brain) Wait(ctx context.Context, name string, timeout time.Duration) (string, bool) {
	if b.Chat == nil {
		return "", false
	}
	t, done := b.Chat.Wait(ctx, name, timeout)
	if !done {
		return "", false
	}
	return t.Text, true
}

// Last implements voice.Brain.
func (b *Brain) Last(name string) (string, bool, error) {
	if b.Chat == nil {
		return "", false, errNoChat
	}
	c, err := b.Chat.Conversation(name)
	if err != nil {
		return "", false, err
	}
	for i := len(c.Turns) - 1; i >= 0; i-- {
		if c.Turns[i].Role != "user" {
			return c.Turns[i].Text, c.Running, nil
		}
	}
	return "", c.Running, nil
}

// Stop implements voice.Brain.
func (b *Brain) Stop(name string) error {
	if b.Chat == nil {
		return errNoChat
	}
	return b.Chat.Stop(name)
}

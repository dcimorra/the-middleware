package main

import (
	"fmt"

	"github.com/dcimorra/the-middleware/internal/api"
	"github.com/dcimorra/the-middleware/internal/app"
	"github.com/dcimorra/the-middleware/internal/events"
	voicemod "github.com/dcimorra/the-middleware/internal/modules/voice"
)

// wireVoice gives the speakers' module what the registry could not: the
// conversations they talk to, this node's sites to name, its public
// address for the lines a device is configured with, and the machine's
// firewall through the engine's public ports.
func wireVoice(a *app.App, srv *api.Server, m *voicemod.Module) {
	if b, ok := m.Hub.Brain.(*voicemod.Brain); ok {
		b.Chat = chatManager
		b.Domains = func() []string {
			sm := srv.Sites()
			if sm == nil {
				return nil
			}
			l, err := sm.List()
			if err != nil {
				return nil
			}
			out := make([]string, 0, len(l))
			for _, s := range l {
				out = append(out, s.Domain)
			}
			return out
		}
	}
	if thePublic != nil {
		m.PublicHost = thePublic.PublicIP
	}
	m.Logf = func(format string, args ...any) {
		a.Bus.Emit(events.Event{Type: "voice.log", Actor: "engine", Message: fmt.Sprintf(format, args...)})
	}
	a.Engine.SetHousePublic(m.PublicPorts)
}

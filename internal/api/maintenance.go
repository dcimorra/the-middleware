package api

import (
	"errors"
	"net/http"

	"github.com/dcimorra/the-middleware/internal/auth"
	"github.com/dcimorra/the-middleware/internal/maintenance"
	"github.com/dcimorra/the-middleware/internal/settings"
)

// RegisterMaintenance mounts /maintenance: the node's disk maintenance,
// its runs and the button. When and how it runs is in the settings
// (maintenance), saved with PUT /settings like the rest of them.
func (s *Server) RegisterMaintenance(m *maintenance.Maintainer, cfg func() settings.Maintenance, ai func() bool) {
	s.Handle("GET", Prefix+"/maintenance", "The node's disk maintenance: whether it runs now, when it runs next (zero when only by hand), its settings, whether an AI can look at the reports, and the last runs, newest first", func(w http.ResponseWriter, r *http.Request) (any, error) {
		return map[string]any{
			"running":  m.Running(),
			"next":     m.Next(),
			"settings": cfg().Limits(),
			"ai":       ai(),
			"reports":  m.Reports(),
		}, nil
	})
	s.Handle("POST", Prefix+"/maintenance/run", "Run the disk maintenance now (body: ai? to hand the report to the house's AI); answers at once with the run's first report. 409 while one runs or, with ai, when no AI is available", func(w http.ResponseWriter, r *http.Request) (any, error) {
		if c := auth.FromContext(r.Context()); len(c.Scopes) > 0 {
			return nil, Errorf(http.StatusForbidden, "only the operator runs the node's maintenance")
		}
		var body struct {
			AI bool `json:"ai"`
		}
		if r.ContentLength != 0 {
			if err := ReadJSON(r, &body); err != nil {
				return nil, err
			}
		}
		rep, err := m.Start("manual", body.AI)
		if errors.Is(err, maintenance.ErrRunning) || errors.Is(err, maintenance.ErrNoAI) {
			return nil, Errorf(http.StatusConflict, "%s", err.Error())
		}
		return rep, err
	})
}

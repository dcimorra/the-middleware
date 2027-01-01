package api

import (
	"errors"
	"net/http"

	"github.com/dcimorra/the-middleware/internal/auth"
	"github.com/dcimorra/the-middleware/internal/settings"
	"github.com/dcimorra/the-middleware/internal/sysupdate"
)

// RegisterSystemUpdates mounts /system/os-updates: the machine's own
// updates (internal/sysupdate), the buttons to check, install and reboot.
// Who installs them and when is in the settings (system_updates), saved
// with PUT /settings like the rest of them.
func (s *Server) RegisterSystemUpdates(m *sysupdate.Manager, cfg func() settings.SystemUpdates) {
	operator := func(r *http.Request) error {
		if c := auth.FromContext(r.Context()); len(c.Scopes) > 0 {
			return Errorf(http.StatusForbidden, "only the operator looks after the machine's updates")
		}
		return nil
	}
	s.Handle("GET", Prefix+"/system/os-updates", "The machine's own updates: the last status as root (pending packages, security first; apt's history with who ran each; the boots; whether it waits for a reboot and whether one is scheduled; whether the distribution's daily run is on and needrestart is kept off the house), what runs now, when the house installs next (zero when it does not by itself), the settings, the house's runs and the supervisor's starts of the last 30 days with their likely cause", func(w http.ResponseWriter, r *http.Request) (any, error) {
		if err := operator(r); err != nil {
			return nil, err
		}
		out := map[string]any{
			"running":     m.Running(),
			"next":        m.Next(),
			"settings":    cfg().Limits(),
			"runs":        m.Runs(),
			"restarts":    m.Restarts(),
			"check_error": m.CheckError(),
		}
		if st, ok := m.Status(); ok {
			out["status"] = st
		}
		return out, nil
	})
	s.Handle("POST", Prefix+"/system/os-updates/check", "Refresh the package lists and see what is pending now, as root through the helper; answers at once. 409 while a check or an install runs", func(w http.ResponseWriter, r *http.Request) (any, error) {
		if err := operator(r); err != nil {
			return nil, err
		}
		return sysupdateStarted(m.Start("check", "manual", false))
	})
	s.Handle("POST", Prefix+"/system/os-updates/install", "Install the machine's pending updates now (body: security? for only the security ones; default the settings' choice); answers at once. needrestart restarts the services it marks, never the house's. 409 while a check or an install runs", func(w http.ResponseWriter, r *http.Request) (any, error) {
		if err := operator(r); err != nil {
			return nil, err
		}
		body := struct {
			Security *bool `json:"security"`
		}{}
		if r.ContentLength != 0 {
			if err := ReadJSON(r, &body); err != nil {
				return nil, err
			}
		}
		security := cfg().Security
		if body.Security != nil {
			security = *body.Security
		}
		return sysupdateStarted(m.Start("upgrade", "manual", security))
	})
	s.Handle("POST", Prefix+"/system/os-updates/reboot", "Reboot the machine (body: minutes, 1 to 1440, default 1; or cancel: true to call a scheduled reboot off). Every site of this node is down until the machine is back", func(w http.ResponseWriter, r *http.Request) (any, error) {
		if err := operator(r); err != nil {
			return nil, err
		}
		body := struct {
			Minutes int  `json:"minutes"`
			Cancel  bool `json:"cancel"`
		}{}
		if r.ContentLength != 0 {
			if err := ReadJSON(r, &body); err != nil {
				return nil, err
			}
		}
		if body.Cancel {
			return map[string]any{"ok": true}, sysupdateErr(m.CancelReboot())
		}
		if body.Minutes == 0 {
			body.Minutes = 1
		}
		if body.Minutes < 1 || body.Minutes > 1440 {
			return nil, Errorf(http.StatusBadRequest, "minutes: want 1 to 1440")
		}
		return map[string]any{"ok": true, "minutes": body.Minutes}, sysupdateErr(m.RebootIn(body.Minutes, "manual"))
	})
}

func sysupdateStarted(run sysupdate.Run, err error) (any, error) {
	if err != nil {
		return nil, sysupdateErr(err)
	}
	return run, nil
}

func sysupdateErr(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, sysupdate.ErrRunning):
		return Errorf(http.StatusConflict, "%s", err.Error())
	case errors.Is(err, sysupdate.ErrNoHelper):
		return Errorf(http.StatusServiceUnavailable, "%s", err.Error())
	}
	return err
}

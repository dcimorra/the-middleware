package api

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/dcimorra/the-middleware/internal/auth"
	"github.com/dcimorra/the-middleware/internal/singularity"
)

func (s *Server) singularityOf() *singularity.Engine {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.singular
}

// RegisterSingularity adds the routes of the sites handed whole to an
// agent (internal/singularity): the goal, the switch and the stop, which
// are the operator's alone, and the two the agent's own turn calls to say
// how its goal ended, which are the agent's alone. Everything that is the
// operator's refuses an agent here too, not only by its scope: the switch
// in an agent's reach would be a site's conversation giving itself the
// run of the site.
func (s *Server) RegisterSingularity(e *singularity.Engine) {
	s.mu.Lock()
	s.singular = e
	s.mu.Unlock()
	operator := func(r *http.Request) error {
		if cl := auth.FromContext(r.Context()); cl.Crew != "" || cl.Autopilot || cl.Turn != "" || cl.Delegate() || len(cl.Scopes) > 0 {
			return Errorf(http.StatusForbidden, "only the operator hands a site to an agent, or takes it back")
		}
		return nil
	}
	// its is the agent's own turn, for its own site.
	its := func(r *http.Request, domain string) bool {
		cl := auth.FromContext(r.Context())
		return cl.Singular && cl.Turn == domain
	}
	fail := func(err error) error {
		switch {
		case err == nil:
			return nil
		case errors.Is(err, singularity.ErrNoMission):
			return Errorf(http.StatusNotFound, "%v", err)
		case errors.Is(err, singularity.ErrNotYours):
			return Errorf(http.StatusForbidden, "%v", err)
		}
		var ae *Error
		if errors.As(err, &ae) {
			return err
		}
		return Errorf(http.StatusBadRequest, "%v", err)
	}
	s.Handle("GET", Prefix+"/singularity", "The sites handed whole to an agent on this node: each one's goal, switch, where it stands and how it ended", func(w http.ResponseWriter, r *http.Request) (any, error) {
		if err := operator(r); err != nil {
			return nil, err
		}
		return e.List(), nil
	})
	one := Prefix + "/sites/{domain}/singularity"
	type view struct {
		singularity.Status
		// Exists is false for a site nobody wrote a goal for yet: the
		// answer is then what a new one would start with.
		Exists bool `json:"exists"`
	}
	get := func(domain string) (any, error) {
		st, err := e.Get(domain)
		if errors.Is(err, singularity.ErrNoMission) {
			blank := singularity.Mission{Domain: domain}.Limits()
			blank.Copies = []string{}
			return view{Status: singularity.Status{Mission: blank}}, nil
		}
		return view{Status: st, Exists: true}, fail(err)
	}
	s.Handle("GET", one, "The site's Singularity: the goal its agent works toward by itself, the switch, the model, where it stands (its running turn, next wake, last result), how it ended (status, report), the test copies that are its own and its notebook", func(w http.ResponseWriter, r *http.Request) (any, error) {
		domain, err := domainOf(r)
		if err != nil {
			return nil, err
		}
		if !its(r, domain) {
			if err := operator(r); err != nil {
				return nil, err
			}
		}
		return get(domain)
	})
	s.Handle("PUT", one, "Write the goal the site's agent works toward and its settings (body: goal, provider?, model?, min_minutes?, max_minutes?, quota_percent?); a changed goal starts the mission again. The switch is /on and /off", func(w http.ResponseWriter, r *http.Request) (any, error) {
		if err := operator(r); err != nil {
			return nil, err
		}
		domain, err := domainOf(r)
		if err != nil {
			return nil, err
		}
		var body singularity.Mission
		if err := ReadJSON(r, &body); err != nil {
			return nil, err
		}
		if _, err := e.Set(domain, body); err != nil {
			return nil, fail(err)
		}
		return get(domain)
	})
	s.Handle("DELETE", one, "Forget the site's Singularity: its turn cut, its goal, journal and state gone. The site and its conversations stay", func(w http.ResponseWriter, r *http.Request) (any, error) {
		if err := operator(r); err != nil {
			return nil, err
		}
		domain, err := domainOf(r)
		if err != nil {
			return nil, err
		}
		if err := e.Forget(domain); err != nil {
			return nil, fail(err)
		}
		return map[string]bool{"deleted": true}, nil
	})
	for _, sw := range []struct{ path, what string }{
		{"/on", "Hand the site to its agent: it looks at once, and works by itself until it says the goal is met"},
		{"/off", "Take the site back from its agent; a turn at work finishes"},
		{"/stop", "Stop the site's agent: switched off and its turn cut now"},
		{"/wake", "Have the site's agent look now"},
	} {
		s.Handle("POST", one+sw.path, sw.what, func(w http.ResponseWriter, r *http.Request) (any, error) {
			if err := operator(r); err != nil {
				return nil, err
			}
			domain, err := domainOf(r)
			if err != nil {
				return nil, err
			}
			switch sw.path {
			case "/on":
				err = e.SetEnabled(domain, true)
			case "/off":
				err = e.SetEnabled(domain, false)
			case "/stop":
				err = e.Halt(domain)
			default:
				err = e.Wake(domain)
			}
			if errors.Is(err, singularity.ErrNoMission) {
				return nil, fail(err)
			}
			if err != nil {
				return nil, Errorf(http.StatusConflict, "%v", err)
			}
			return get(domain)
		})
	}
	s.Handle("GET", one+"/journal", "The journal of the site's agent, oldest first (?limit=N, 200 by default): every wake, every turn with the commands it ran and the files it edited, every call to the house and every refusal. The agent cannot write it", func(w http.ResponseWriter, r *http.Request) (any, error) {
		domain, err := domainOf(r)
		if err != nil {
			return nil, err
		}
		if !its(r, domain) {
			if err := operator(r); err != nil {
				return nil, err
			}
		}
		n := 200
		if v, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && v > 0 {
			n = min(v, 5000)
		}
		list, err := e.Journal(domain, n)
		return list, fail(err)
	})
	for _, end := range []struct {
		path, what string
		done       bool
	}{
		{"/done", "(The site's agent) say the goal is met (body: report): the operator is told, and from then on it keeps the site healthy and changes nothing else", true},
		{"/give-up", "(The site's agent) say the goal cannot be met (body: report): the operator is told, and from then on it keeps the site healthy and changes nothing else", false},
	} {
		s.Handle("POST", one+end.path, end.what, func(w http.ResponseWriter, r *http.Request) (any, error) {
			domain, err := domainOf(r)
			if err != nil {
				return nil, err
			}
			// Its own word: the operator who wants the mission over
			// switches it off, and does not sign its report.
			if !its(r, domain) {
				return nil, fail(singularity.ErrNotYours)
			}
			var body struct {
				Report string `json:"report"`
			}
			if err := ReadJSON(r, &body); err != nil {
				return nil, err
			}
			m, err := e.Declare(domain, auth.FromContext(r.Context()).Conversation, end.done, body.Report)
			if err != nil {
				return nil, fail(err)
			}
			return m, nil
		})
	}
}

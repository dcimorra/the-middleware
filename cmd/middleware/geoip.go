package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"

	"github.com/dcimorra/the-middleware/internal/app"
	"github.com/dcimorra/the-middleware/internal/events"
	"github.com/dcimorra/the-middleware/internal/geoip"
)

// orderGeoIP wraps nothing; it only has to be built before the first
// request, which every hook is.
const orderGeoIP = orderInbound - 1

// theGeoIP keeps data/geoip/ current; the API reads its status.
var theGeoIP *geoip.Updater

func init() {
	hookBuilders = append(hookBuilders, hookBuilder{Name: "geoip", Order: orderGeoIP, Build: buildGeoIP})
}

// buildGeoIP loads the country table here, while the app is still being
// put together, and not in Run: Run starts with the doors open, and a
// site with an allow list by country would turn away whoever came in the
// second the table took to read.
func buildGeoIP(a *app.App) app.Hook {
	u := &geoip.Updater{
		Dir: filepath.Join(dataDir(a), "geoip"),
		Log: func(level, msg string) {
			a.Bus.Emit(events.Event{Type: "geoip", Actor: "engine", Level: level, Message: msg})
		},
	}
	if err := u.Load(); err != nil && !errors.Is(err, os.ErrNotExist) {
		u.Log("warn", "the country table on disk did not load: "+err.Error())
	}
	theGeoIP = u
	return hook{run: func(ctx context.Context) { go u.Run(ctx) }}
}

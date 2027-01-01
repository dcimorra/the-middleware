// Package settings is data/settings.json: what this installation decided
// that is not about one site. It is small on purpose. Anything about a site
// goes in its manifest; anything about a module goes in the module store.
package settings

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/dcimorra/the-middleware/internal/cgroups"
	"github.com/dcimorra/the-middleware/internal/fsx"
	"github.com/dcimorra/the-middleware/internal/manifest"
)

// Format is the file's shape. A file without it was written before
// max_concurrent could mean "computed": there 8 was the default written on
// every save, and is read as computed (see Load).
const Format = 2

// Settings is the file.
type Settings struct {
	// Format is the shape the file was last written in.
	Format int `json:"format,omitempty"`
	// PanelDomain answers the panel. Empty means loopback only.
	PanelDomain string `json:"panel_domain,omitempty"`
	// Listen is the loopback address the tunnel door pushes to.
	Listen string `json:"listen,omitempty"`
	// Ports is the site port range.
	Ports struct {
		From int `json:"from,omitempty"`
		To   int `json:"to,omitempty"`
	} `json:"ports"`
	// VisitorTheme is the design of the visitor pages that belong to no
	// site, and of sites that did not choose one (see internal/pages).
	// It replaces a "pages" text override that nothing ever read.
	VisitorTheme string `json:"visitor_theme,omitempty"`
	// Agents caps how many conversations run at once.
	Agents Agents `json:"agents"`
	// Deps is how the external CLIs are kept.
	Deps Deps `json:"deps"`
	// Autofix hands a site that went down to its agent (internal/autofix).
	Autofix Autofix `json:"autofix"`
	// Automation is the house's AI for what nobody asked for at that
	// moment: repairing a site that arrived from a move and does not start,
	// the automatic repairs. Apart from the house's conversation, whose own
	// picker says whom the operator talks to there.
	Automation Automation `json:"automation"`
	// Autopilot is the house's autonomous agent (internal/autopilot): its
	// switch and the brakes it cannot change itself.
	Autopilot Autopilot `json:"autopilot"`
	// Cache is the house's response cache budget.
	Cache Cache `json:"cache"`
	// Update is whether this program updates itself (internal/update).
	Update Update `json:"update"`
	// Sites is what every site gets that its manifest does not say.
	Sites Sites `json:"sites"`
	// Browsers is the node's pool of browsers the sites take in turn
	// (internal/browsers).
	Browsers Browsers `json:"browsers"`
	// Proxies are the hops in front of this node believed about who the
	// visitor is (internal/edge).
	Proxies Proxies `json:"proxies"`
	// Maintenance is the node's disk care (internal/maintenance): when it
	// runs by itself, whether it reaches the system as root through the
	// helper, and whether the house's AI looks at what it found.
	Maintenance Maintenance `json:"maintenance"`
	// SystemUpdates is the machine's own updates (internal/sysupdate):
	// whether the house installs them instead of the distribution, when,
	// which, and whether it reboots the machine when one asks for it.
	SystemUpdates SystemUpdates `json:"system_updates"`
}

// SystemUpdates is who installs the machine's updates and when. Off by
// default, the distribution's own daily run (unattended-upgrades) goes
// on as it came, and the house only follows it: what is pending, what
// ran, the reboots.
type SystemUpdates struct {
	// Managed hands the updates to the house: the distribution's daily
	// run is switched off and the house installs them on its schedule.
	Managed bool `json:"managed,omitempty"`
	// Every is "daily" (the default), "weekly" (Mondays) or "manual"
	// (only from the button).
	Every string `json:"every,omitempty"`
	// At is the machine's local time, "HH:MM"; empty is 05:00.
	At string `json:"at,omitempty"`
	// Security installs only the security updates; otherwise all of them.
	Security bool `json:"security,omitempty"`
	// Reboot reboots the machine at RebootAt when an update asks for it
	// (a new kernel, libc). Off, the panel says it waits and the operator
	// reboots from the button.
	Reboot bool `json:"reboot,omitempty"`
	// RebootAt is the machine's local time, "HH:MM"; empty is 05:30.
	RebootAt string `json:"reboot_at,omitempty"`
}

// Limits fills the defaults.
func (u SystemUpdates) Limits() SystemUpdates {
	if u.Every == "" {
		u.Every = "daily"
	}
	if u.At == "" {
		u.At = "05:00"
	}
	if u.RebootAt == "" {
		u.RebootAt = "05:30"
	}
	return u
}

// Cron is the upgrade's schedule as a five-field expression, "" when the
// house does not install them by itself.
func (u SystemUpdates) Cron() string {
	u = u.Limits()
	if !u.Managed {
		return ""
	}
	hh, mm, _ := strings.Cut(u.At, ":")
	h, _ := strconv.Atoi(hh)
	n, _ := strconv.Atoi(mm)
	switch u.Every {
	case "daily":
		return fmt.Sprintf("%d %d * * *", n, h)
	case "weekly":
		return fmt.Sprintf("%d %d * * 1", n, h)
	}
	return ""
}

// Validate refuses a frequency or a time the house cannot keep to.
func (u SystemUpdates) Validate() error {
	switch u.Every {
	case "", "daily", "weekly", "manual":
	default:
		return fmt.Errorf("system_updates.every: %q is not one of daily, weekly or manual", u.Every)
	}
	for name, v := range map[string]string{"at": u.At, "reboot_at": u.RebootAt} {
		if v != "" && !validClock(v) {
			return fmt.Errorf("system_updates.%s: %q is not a time HH:MM", name, v)
		}
	}
	return nil
}

func validClock(v string) bool {
	hh, mm, ok := strings.Cut(v, ":")
	h, err1 := strconv.Atoi(hh)
	n, err2 := strconv.Atoi(mm)
	return ok && err1 == nil && err2 == nil && len(hh) == 2 && len(mm) == 2 && h >= 0 && h <= 23 && n >= 0 && n <= 59
}

// Maintenance is when and how the node's disk maintenance runs. Off by
// default: it deletes things, and a node whose disk is fine has no reason
// to. The button runs it whatever is chosen here.
type Maintenance struct {
	// Every is "" (only by hand), "daily", "weekly" (Mondays) or
	// "monthly" (the 1st).
	Every string `json:"every,omitempty"`
	// At is the machine's local time it runs at, "HH:MM"; empty is 04:00,
	// when a node is quietest.
	At string `json:"at,omitempty"`
	// System also cleans the machine as root, through the helper: the
	// journal, the package cache, old rotated logs in /var/log, core
	// dumps, docker's leftovers; and measures the whole disk as root, so
	// nothing is hidden from the report by permissions.
	System bool `json:"system,omitempty"`
	// AI hands every report to the house's AI to find where the space is
	// going. A run from the button asks for it on its own.
	AI bool `json:"ai,omitempty"`
	// EventsDays is how many days of the events journal (data/events) are
	// kept; 0 is DefaultEventsDays.
	EventsDays int `json:"events_days,omitempty"`
	// AccessDays is how many days of the sites' access log archives are
	// kept; 0 is all of them, as the recorder does (the operator may be
	// bound by law to keep who called).
	AccessDays int `json:"access_days,omitempty"`
	// JournalMB is what systemd's journal is vacuumed down to; 0 is
	// DefaultJournalMB.
	JournalMB int `json:"journal_mb,omitempty"`
}

// The maintenance's defaults.
const (
	DefaultEventsDays = 90
	DefaultJournalMB  = 500
)

// Limits fills the defaults.
func (m Maintenance) Limits() Maintenance {
	if m.At == "" {
		m.At = "04:00"
	}
	if m.EventsDays <= 0 {
		m.EventsDays = DefaultEventsDays
	}
	if m.JournalMB <= 0 {
		m.JournalMB = DefaultJournalMB
	}
	return m
}

// Cron is the schedule as a five-field expression, "" when it only runs
// by hand.
func (m Maintenance) Cron() string {
	m = m.Limits()
	hh, mm, _ := strings.Cut(m.At, ":")
	h, _ := strconv.Atoi(hh)
	n, _ := strconv.Atoi(mm)
	switch m.Every {
	case "daily":
		return fmt.Sprintf("%d %d * * *", n, h)
	case "weekly":
		return fmt.Sprintf("%d %d * * 1", n, h)
	case "monthly":
		return fmt.Sprintf("%d %d 1 * *", n, h)
	}
	return ""
}

// Validate refuses a frequency, a time or a size the maintenance cannot
// keep to.
func (m Maintenance) Validate() error {
	switch m.Every {
	case "", "daily", "weekly", "monthly":
	default:
		return fmt.Errorf("maintenance.every: %q is not one of daily, weekly, monthly or empty", m.Every)
	}
	if m.At != "" {
		hh, mm, ok := strings.Cut(m.At, ":")
		h, err1 := strconv.Atoi(hh)
		n, err2 := strconv.Atoi(mm)
		if !ok || err1 != nil || err2 != nil || len(hh) != 2 || len(mm) != 2 || h < 0 || h > 23 || n < 0 || n > 59 {
			return fmt.Errorf("maintenance.at: %q is not a time HH:MM", m.At)
		}
	}
	if m.EventsDays < 0 || m.EventsDays > 3650 {
		return errors.New("maintenance.events_days: want 1 to 3650 days")
	}
	if m.AccessDays < 0 || m.AccessDays > 3650 {
		return errors.New("maintenance.access_days: want 0 (keep all) to 3650 days")
	}
	if m.JournalMB < 0 || (m.JournalMB > 0 && m.JournalMB < 50) || m.JournalMB > 100000 {
		return errors.New("maintenance.journal_mb: want 50 to 100000 MB")
	}
	return nil
}

// Proxies are the hops in front of the node whose word on the visitor is
// believed: Cloudflare's ranges, unless switched off, and the operator's
// own (a load balancer, another CDN, a proxy on another machine). Loopback
// is always believed: a tunnel's connector is there.
type Proxies struct {
	// NoCloudflare stops believing Cloudflare's ranges. Off by default,
	// that is Cloudflare believed: an installation behind the orange cloud
	// that lost it on an upgrade would see every visitor as Cloudflare.
	NoCloudflare bool `json:"no_cloudflare,omitempty"`
	// Ranges are the operator's proxies: CIDR ranges or bare addresses.
	Ranges []string `json:"ranges,omitempty"`
}

// Cloudflare says whether Cloudflare's ranges are believed.
func (p Proxies) Cloudflare() bool { return !p.NoCloudflare }

// Validate refuses a range that does not parse, and one so wide it would
// believe the whole internet: a /0 in this list is every visitor writing
// its own address.
func (p Proxies) Validate() error {
	for _, r := range p.Ranges {
		r = strings.TrimSpace(r)
		if r == "" {
			continue
		}
		var bits, size int
		if strings.Contains(r, "/") {
			pr, err := netip.ParsePrefix(r)
			if err != nil {
				return fmt.Errorf("proxies.ranges: %q is not an address or a CIDR range", r)
			}
			bits, size = pr.Bits(), pr.Addr().BitLen()
		} else {
			a, err := netip.ParseAddr(r)
			if err != nil {
				return fmt.Errorf("proxies.ranges: %q is not an address or a CIDR range", r)
			}
			bits, size = a.BitLen(), a.BitLen()
		}
		if (size == 32 && bits < 8) || (size == 128 && bits < 16) {
			return fmt.Errorf("proxies.ranges: %q is too wide: it would believe whole parts of the internet about who they are", r)
		}
	}
	return nil
}

// Browsers is how many browsers this node keeps for its sites, and how
// long one taken and left unused stays with its site.
type Browsers struct {
	// Count is the pool's size: absent (null) is the number recommended
	// for the machine (RecommendedBrowsers), 0 is none. A pointer
	// because both are choices: the zero of an int would make "none"
	// and "what the machine can hold" the same number.
	Count *int `json:"count,omitempty"`
	// IdleMinutes is how long a taken browser may go without a command
	// before the house takes it back; 0 is DefaultBrowserIdle.
	IdleMinutes int `json:"idle_minutes,omitempty"`
}

// MaxBrowsers is the ceiling of Browsers.Count.
const MaxBrowsers = 32

// BrowserMemory is what one browser of the pool is counted as holding
// when the recommended number is computed: a Chromium with a page or two
// open, which is 300 to 600 MB on the sites that are built here.
const BrowserMemory = 512 << 20

// DefaultBrowserIdle is how long a browser taken and forgotten stays
// with its site.
const DefaultBrowserIdle = 15 * time.Minute

// RecommendedBrowsers is the pool the machine can hold beside its sites
// and their agents: a quarter of the memory at BrowserMemory each, and
// one for every two cores (a page that renders takes a core while it
// does), the smaller of the two, from 1 to 8. A browser per two cores
// left a 2-core VPS with one, which is the one the operator watches;
// more than 8 nobody has asked for, and the operator may write more.
// Unknown memory recommends 1.
func RecommendedBrowsers(m cgroups.Machine) int {
	if m.Memory <= 0 {
		return 1
	}
	n := int(m.Memory / 4 / BrowserMemory)
	if m.CPUs > 0 {
		n = min(n, m.CPUs/2)
	}
	return min(max(n, 1), 8)
}

// In is the pool's size on m and whether it is the recommended one.
func (b Browsers) In(m cgroups.Machine) (int, bool) {
	if b.Count == nil {
		return RecommendedBrowsers(m), true
	}
	return *b.Count, false
}

// Idle is IdleMinutes with its default.
func (b Browsers) Idle() time.Duration {
	if b.IdleMinutes <= 0 {
		return DefaultBrowserIdle
	}
	return time.Duration(b.IdleMinutes) * time.Minute
}

// Validate refuses a pool the house cannot mean.
func (b Browsers) Validate() error {
	if b.Count != nil && (*b.Count < 0 || *b.Count > MaxBrowsers) {
		return fmt.Errorf("browsers.count: want 0 to %d, or nothing for the recommended number", MaxBrowsers)
	}
	if b.IdleMinutes < 0 || b.IdleMinutes > 24*60 {
		return fmt.Errorf("browsers.idle_minutes: want 1 to %d minutes, or 0 for %d", 24*60, int(DefaultBrowserIdle/time.Minute))
	}
	return nil
}

// Sites holds the house-wide defaults of the sites' budgets.
type Sites struct {
	// DefaultLimits is every site's cgroup budget where its manifest's
	// limits block leaves a field out. Empty by default: a memory ceiling
	// guessed for everyone would kill some working site on the upgrade
	// that brought it, so the operator sets one knowing the sites.
	DefaultLimits *manifest.Limits `json:"default_limits,omitempty"`
}

// Validate holds the defaults to a manifest's rules.
func (s Sites) Validate() error { return s.DefaultLimits.Validate("sites.default_limits") }

// Update is the self-update. The newest release is looked for every
// EveryMinutes (an hour unless set); one found is installed by itself only
// with Auto on, off by default, and otherwise waits for the button.
type Update struct {
	Auto         bool `json:"auto,omitempty"`
	EveryMinutes int  `json:"every_minutes,omitempty"`
}

// DefaultUpdateMinutes is how often a new release is looked for.
const DefaultUpdateMinutes = 60

// Every is the interval between checks, with its default.
func (u Update) Every() time.Duration {
	if u.EveryMinutes <= 0 {
		return DefaultUpdateMinutes * time.Minute
	}
	return time.Duration(u.EveryMinutes) * time.Minute
}

// Validate refuses an interval that is not a whole number of minutes from
// one minute to a week.
func (u Update) Validate() error {
	if u.EveryMinutes < 0 || u.EveryMinutes > 7*24*60 {
		return fmt.Errorf("update.every_minutes: want 1 to %d minutes", 7*24*60)
	}
	return nil
}

// Cache is the memory every site's response cache shares. The sum is what
// leaves a machine without memory, not one site, so the house holds the
// budget and takes from the largest when it is over.
type Cache struct {
	MaxMB int `json:"max_mb,omitempty"`
}

// Bytes is the budget with its default, 256 MB.
func (c Cache) Bytes() int64 {
	if c.MaxMB <= 0 {
		return 256 << 20
	}
	return int64(c.MaxMB) << 20
}

// Autofix is the automatic repair's switch and brakes. Off by default:
// it acts while the operator sleeps, so the brakes are the important part.
type Autofix struct {
	Enabled bool `json:"enabled,omitempty"`
	// Attempts per fault, then it stops and leaves it to the operator.
	Attempts int `json:"attempts,omitempty"`
	// WaitMinutes between attempts on one site.
	WaitMinutes int `json:"wait_minutes,omitempty"`
	// DailyUSD caps what all repairs together may spend in a day.
	DailyUSD float64 `json:"daily_usd,omitempty"`
}

// Automation is the house's AI for automatic work: an agent provider
// ("claude") and its model ("opus"). Empty is none, and what would use it
// does without.
type Automation struct {
	Provider string `json:"provider,omitempty"`
	Model    string `json:"model,omitempty"`
}

// On says one is configured.
func (a Automation) On() bool { return a.Provider != "" }

// Autopilot is the autonomous agent's switch and its brakes. It acts on
// its own for hours, creates sites and spends money, so it is off until
// the operator turns it on, and what holds it back is here, in a file its
// jail denies and behind routes its socket caller is refused: the agent
// reads its limits, it never writes them.
type Autopilot struct {
	Enabled bool `json:"enabled,omitempty"`
	// Provider and Model run its turns and the ones it hands to sites;
	// Claude by default, the model its alias names.
	Provider string `json:"provider,omitempty"`
	Model    string `json:"model,omitempty"`
	// SitesPerWeek is how many sites it may create in any seven days; a
	// negative value is none.
	SitesPerWeek int `json:"sites_per_week,omitempty"`
	// Zones are the names a site it creates may have: one of them or a
	// name under one. Empty is any name the house can publish.
	Zones []string `json:"zones,omitempty"`
	// Publish is what happens to a site it creates: "auto" (the default,
	// the operator's choice when it was built) publishes it as a site made
	// at the panel would be, "ask" keeps it off the internet until the
	// operator approves it.
	Publish string `json:"publish,omitempty"`
	// MinMinutes and MaxMinutes bound when it may ask to be woken next.
	MinMinutes int `json:"min_minutes,omitempty"`
	MaxMinutes int `json:"max_minutes,omitempty"`
	// QuotaPercent is the share of a subscription window above which it
	// does not start a turn, so the operator's own work keeps the rest.
	// It is the brake on what it uses: the operator asked for no dollar
	// caps, only the window it works in.
	QuotaPercent float64 `json:"quota_percent,omitempty"`
	// ContextPercent is read and no longer used: every wake is a new
	// conversation (the session once went on until this share was full).
	ContextPercent int `json:"context_percent,omitempty"`
}

// Limits fills the defaults: Claude with Opus, two sites a week,
// published at once, woken between 15 minutes and 12 hours, 80 % of a
// window, a new session at 60 % of the context.
func (a Autopilot) Limits() Autopilot {
	if a.Provider == "" {
		a.Provider = "claude"
		if a.Model == "" {
			a.Model = "opus"
		}
	}
	if a.SitesPerWeek == 0 {
		a.SitesPerWeek = 2
	}
	if a.SitesPerWeek < 0 {
		a.SitesPerWeek = 0
	}
	if a.Publish != "ask" {
		a.Publish = "auto"
	}
	if a.MinMinutes <= 0 {
		a.MinMinutes = 15
	}
	if a.MaxMinutes <= 0 {
		a.MaxMinutes = 12 * 60
	}
	if a.MaxMinutes < a.MinMinutes {
		a.MaxMinutes = a.MinMinutes
	}
	if a.QuotaPercent <= 0 || a.QuotaPercent > 100 {
		a.QuotaPercent = 80
	}
	if a.ContextPercent <= 0 || a.ContextPercent > 95 {
		a.ContextPercent = 60
	}
	return a
}

// Validate refuses what the brakes cannot mean.
func (a Autopilot) Validate() error {
	switch a.Publish {
	case "", "ask", "auto":
	default:
		return fmt.Errorf("autopilot.publish: %q is not ask or auto", a.Publish)
	}
	if a.MinMinutes < 0 || a.MaxMinutes < 0 || a.MinMinutes > 7*24*60 || a.MaxMinutes > 7*24*60 {
		return fmt.Errorf("autopilot: wake bounds are 1 to %d minutes", 7*24*60)
	}
	for _, z := range a.Zones {
		if !manifest.ValidDomain(z) {
			return fmt.Errorf("autopilot.zones: %q is not a domain", z)
		}
	}
	return nil
}

// Limits fills the defaults: 2 attempts, 30 minutes, 2 USD a day.
func (a Autofix) Limits() Autofix {
	if a.Attempts <= 0 {
		a.Attempts = 2
	}
	if a.WaitMinutes <= 0 {
		a.WaitMinutes = 30
	}
	if a.DailyUSD <= 0 {
		a.DailyUSD = 2
	}
	return a
}

// Deps is the section about the programs the modules run (the agent
// CLIs). They come from npm and have release channels of their own, so
// the installation checks for a newer one every EveryHours (a day unless
// set) and, by default, installs it: a CLI a year behind is a chat that
// stops working one day with nobody having changed anything here. The
// interval is the operator's because a vendor's release can be the one
// that brings a new model, and a day is long to wait for it.
type Deps struct {
	// AutoUpdate installs a newer release when the check finds one. Off,
	// the check only reports it in the panel.
	AutoUpdate *bool `json:"auto_update,omitempty"`
	EveryHours int   `json:"every_hours,omitempty"`
}

// AutoUpdateOn reports the setting with its default (on).
func (d Deps) AutoUpdateOn() bool { return d.AutoUpdate == nil || *d.AutoUpdate }

// DefaultDepsHours is how often the programs are checked when unset.
const DefaultDepsHours = 24

// MaxDepsHours is a month: longer is a check nobody remembers is on.
const MaxDepsHours = 30 * 24

// Every is the interval between checks, with its default.
func (d Deps) Every() time.Duration {
	if d.EveryHours <= 0 {
		return DefaultDepsHours * time.Hour
	}
	return time.Duration(d.EveryHours) * time.Hour
}

// Validate refuses an interval outside one hour to a month.
func (d Deps) Validate() error {
	if d.EveryHours < 0 || d.EveryHours > MaxDepsHours {
		return fmt.Errorf("deps.every_hours: want 1 to %d hours", MaxDepsHours)
	}
	return nil
}

// Agents is the concurrency section. Every agent turn is a CLI process
// with a model behind it, and a machine that serves forty sites cannot
// run forty of them at once; the cap is house-wide, with a few slots kept
// for the installation's own conversation so the operator can still ask
// the house what is going on when every site is busy.
type Agents struct {
	// MaxConcurrent is the number of turns running at once, all
	// conversations together. 1..64, or 0 for computed from the machine
	// (MaxConcurrentFor).
	MaxConcurrent int `json:"max_concurrent"`
	// ReservedForHouse is how many of those only the middleware
	// conversation may take. Less than MaxConcurrent.
	ReservedForHouse int `json:"reserved_for_house"`
	// PerProvider caps one provider's share; 0 means no cap of its own.
	PerProvider map[string]int `json:"per_provider"`
	// DefaultProvider runs a conversation whose manifest names none.
	DefaultProvider string `json:"default_provider"`
	// SiteDailyUSD is what a site may spend through the site door in a
	// day when its manifest says nothing (claude_api.daily_usd).
	SiteDailyUSD float64 `json:"site_daily_usd,omitempty"`
	// CPUCores and MemoryMax replace the agents' cgroup ceiling computed
	// from the machine (cgroups.Machine.DefaultLimits); zero and empty
	// are computed. MemoryMax is a size as docker writes it ("8g").
	CPUCores  int    `json:"cpu_cores,omitempty"`
	MemoryMax string `json:"memory_max,omitempty"`
	// Rules are the operator's own rules for every agent this house
	// runs, in their words and whatever the provider or the model: how
	// they want interfaces drawn, which stack, which tone. They are said
	// at the end of every preamble (chat.OperatorRules). They live here
	// and not in the embedded guide because the guide is the same in
	// every installation and these are one person's taste: a rule about
	// icons was once written into the guide and reached everybody who
	// installed the house.
	Rules string `json:"rules,omitempty"`
	// External opens the house to AI tools outside it (api/mcp.go): the
	// MCP server at /api/v1/mcp and the OAuth sign-in a connector of an
	// AI app goes through. Off, both answer as routes that do not exist:
	// an OAuth discovery address answered from a panel kept behind its
	// key would say the panel is there.
	External bool `json:"external,omitempty"`
}

// MaxRules is the size of Agents.Rules: they are sent with every turn of
// every conversation, and a page of them is a rule book nobody follows.
const MaxRules = 8000

// SiteDaily is SiteDailyUSD with its default.
func (a Agents) SiteDaily() float64 {
	if a.SiteDailyUSD > 0 {
		return a.SiteDailyUSD
	}
	return 5
}

// MaxAgents is the ceiling of MaxConcurrent.
const MaxAgents = 64

// TurnMemory is what one agent turn is counted as holding when the number
// of turns is computed: a CLI, its model's context and, often, a browser.
const TurnMemory = 3 << 29 // 1.5 GiB

// MaxConcurrentFor is the computed cap: the agents' memory ceiling over
// TurnMemory, from 2 to 64. It was 8 everywhere: too many turns for a
// 4 GB VPS, whose agents' ceiling then killed them one after another,
// and too few for 64 GB. Unknown memory keeps the old 8.
func MaxConcurrentFor(agentsMemory int64) int {
	if agentsMemory <= 0 {
		return 8
	}
	n := int(agentsMemory / TurnMemory)
	return min(max(n, 2), MaxAgents)
}

// Machine is the machine the computed values are sized from; tests
// replace it.
var Machine = cgroups.ThisMachine

// Limits is the agents' cgroup budget on m: the computed one with the
// operator's numbers in its place. A lower memory ceiling brings the
// point where the kernel starts squeezing down with it (three quarters,
// the computed quarter-to-third ratio), or high would sit above max.
func (a Agents) Limits(m cgroups.Machine) cgroups.Limits {
	l := m.DefaultLimits()
	if a.CPUCores > 0 {
		l.CPUCores = a.CPUCores
		if m.CPUs > 0 && l.CPUCores > m.CPUs {
			l.CPUCores = m.CPUs
		}
	}
	if a.MemoryMax != "" {
		if v, err := cgroups.ParseBytes(a.MemoryMax); err == nil && v > 0 {
			l.MemoryMax = v
			l.MemoryHigh = v / 4 * 3
		}
	}
	return l
}

// Concurrency is the cap in force on m and whether it was computed.
func (a Agents) Concurrency(m cgroups.Machine) (int, bool) {
	if a.MaxConcurrent > 0 {
		return a.MaxConcurrent, false
	}
	return MaxConcurrentFor(a.Limits(m).MemoryMax), true
}

// Resolved is the section with the computed cap in place of a zero and
// the reserved slots kept under it: an operator's 4 reserved on a machine
// that computes 2 leaves one slot for everyone else rather than none.
func (a Agents) Resolved(m cgroups.Machine) Agents {
	a.MaxConcurrent, _ = a.Concurrency(m)
	if a.ReservedForHouse >= a.MaxConcurrent {
		a.ReservedForHouse = a.MaxConcurrent - 1
	}
	if a.ReservedForHouse < 0 {
		a.ReservedForHouse = 0
	}
	return a
}

// DefaultAgents is the section a fresh installation runs with: the cap
// computed from the machine.
func DefaultAgents() Agents {
	return Agents{MaxConcurrent: 0, ReservedForHouse: 1, PerProvider: map[string]int{"claude": 0, "agy": 0, "opencode": 0}, DefaultProvider: "claude"}
}

// Validate says what is wrong with the section, if anything, on this
// machine.
func (a Agents) Validate() error { return a.ValidateOn(Machine()) }

// ValidateOn is Validate on m: with the cap computed, the reserved slots
// are held to the number it computes there.
func (a Agents) ValidateOn(m cgroups.Machine) error {
	if a.MaxConcurrent < 0 || a.MaxConcurrent > MaxAgents {
		return fmt.Errorf("agents.max_concurrent: want 1..%d, or 0 for computed", MaxAgents)
	}
	if n, computed := a.Concurrency(m); a.ReservedForHouse < 0 || a.ReservedForHouse >= n {
		if computed {
			return fmt.Errorf("agents.reserved_for_house: want 0 <= reserved < %d (max_concurrent computed on this machine)", n)
		}
		return errors.New("agents.reserved_for_house: want 0 <= reserved < max_concurrent")
	}
	for k, v := range a.PerProvider {
		if v < 0 || v > MaxAgents {
			return fmt.Errorf("agents.per_provider.%s: want 0..%d", k, MaxAgents)
		}
	}
	if a.DefaultProvider == "" {
		return errors.New("agents.default_provider: empty")
	}
	if a.CPUCores < 0 {
		return errors.New("agents.cpu_cores: cannot be negative (0 is computed)")
	}
	if len(a.Rules) > MaxRules {
		return fmt.Errorf("agents.rules: %d bytes, want at most %d (they are sent with every turn)", len(a.Rules), MaxRules)
	}
	if !utf8.ValidString(a.Rules) || strings.ContainsRune(a.Rules, 0) {
		return errors.New("agents.rules: want text")
	}
	if a.MemoryMax != "" {
		if v, err := cgroups.ParseBytes(a.MemoryMax); err != nil {
			return fmt.Errorf("agents.memory_max: %v", err)
		} else if v < 256<<20 {
			return errors.New("agents.memory_max: want at least 256m (empty is computed)")
		}
	}
	return nil
}

// Defaults are what a fresh installation runs with.
func Defaults() Settings {
	var s Settings
	s.Listen = "127.0.0.1:46100"
	s.Ports.From, s.Ports.To = 33000, 47000
	s.Agents = DefaultAgents()
	return s
}

// Path is where the file lives under a root.
func Path(root string) string { return filepath.Join(root, "data", "settings.json") }

// Load reads the file, returning defaults when it does not exist yet.
func Load(root string) (Settings, error) {
	s := Defaults()
	err := fsx.ReadJSON(Path(root), &s)
	if err != nil && !os.IsNotExist(err) {
		return s, err
	}
	s.migrate()
	s.Fill()
	return s, nil
}

// migrate brings a file written before Format up to it. Until then every
// save wrote max_concurrent, so 8 there is the old default that nobody
// chose, and becomes computed; any other number was the operator's and
// stays. An operator who had typed 8 on purpose gets the computed number:
// the file cannot tell the two apart, and the panel shows which applies.
func (s *Settings) migrate() {
	if s.Format < 2 && s.Agents.MaxConcurrent == 8 {
		s.Agents.MaxConcurrent = 0
	}
	s.Format = Format
}

// Fill puts the defaults where a field was left empty: a file from before
// a section existed, or a PUT from a panel that does not know it yet,
// must not turn into "no agents may run".
func (s *Settings) Fill() {
	if s.Listen == "" {
		s.Listen = "127.0.0.1:46100"
	}
	if s.Ports.From == 0 || s.Ports.To == 0 {
		s.Ports.From, s.Ports.To = 33000, 47000
	}
	d := DefaultAgents()
	if s.Agents.MaxConcurrent == 0 && s.Agents.DefaultProvider == "" && s.Agents.PerProvider == nil {
		s.Agents = d
		return
	}
	if s.Agents.DefaultProvider == "" {
		s.Agents.DefaultProvider = d.DefaultProvider
	}
	if s.Agents.PerProvider == nil {
		s.Agents.PerProvider = d.PerProvider
	}
}

// ValidListen refuses a listen address the next start could not bind: it
// was any string, "127.0.0.1" without a port made net.Listen fail at the
// restart, and systemd brought the supervisor back to fail again, with
// every site behind it. The port must be a number: a service name would
// parse, and it would mean another port on another machine's
// /etc/services. Zero is refused too, since the kernel would pick one
// that nothing knows to dial.
func ValidListen(addr string) error {
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("listen: %q is not host:port", addr)
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 {
		return fmt.Errorf("listen: want a port from 1 to 65535, not %q", port)
	}
	return nil
}

// Save writes the file atomically.
func Save(root string, s Settings) error {
	// Whatever is saved now was read or sent in this shape: an 8 from
	// here on is a choice.
	s.Format = Format
	return fsx.WriteJSON(Path(root), s, 0o644)
}

// Root resolves the installation root: the flag, then MIDDLEWARE_ROOT, then
// the current directory if it already holds a sites/ folder, then the
// system default.
func Root(flag string) string {
	if flag != "" {
		return flag
	}
	if v := os.Getenv("MIDDLEWARE_ROOT"); v != "" {
		return v
	}
	if wd, err := os.Getwd(); err == nil && fsx.Exists(filepath.Join(wd, "sites")) {
		return wd
	}
	return "/srv/middleware"
}

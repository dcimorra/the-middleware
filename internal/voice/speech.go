package voice

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"
)

// STT turns 16 kHz 16 bit mono PCM into text.
type STT interface {
	Transcribe(ctx context.Context, pcm []byte) (string, error)
}

// TTS turns text into a WAV file the device can play.
type TTS interface {
	Speak(ctx context.Context, text string) ([]byte, error)
}

// clips are the replies waiting to be fetched: the device plays a reply by
// fetching a URL, as it fetches Home Assistant's. Each is under a random
// name, there for five minutes, and gone once fetched twice (hassmic may
// fetch again after a failed start); nobody can list them.
type clips struct {
	mu  sync.Mutex
	m   map[string]clip
	now func() time.Time
}

type clip struct {
	wav     []byte
	expires time.Time
	fetches int
}

func newClips(now func() time.Time) *clips { return &clips{m: map[string]clip{}, now: now} }

func (c *clips) put(wav []byte) string {
	b := make([]byte, 16)
	rand.Read(b)
	name := hex.EncodeToString(b)
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	for k, v := range c.m {
		if now.After(v.expires) {
			delete(c.m, k)
		}
	}
	c.m[name] = clip{wav: wav, expires: now.Add(5 * time.Minute)}
	return name
}

func (c *clips) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/a/"), ".wav")
	c.mu.Lock()
	v, ok := c.m[name]
	if ok && c.now().After(v.expires) {
		delete(c.m, name)
		ok = false
	}
	if ok {
		v.fetches++
		if v.fetches >= 2 {
			delete(c.m, name)
		} else {
			c.m[name] = v
		}
	}
	c.mu.Unlock()
	if !ok || r.Method != http.MethodGet {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "audio/wav")
	w.Header().Set("Cache-Control", "no-store")
	w.Write(v.wav)
}

var (
	mdLink   = regexp.MustCompile(`\[([^\]]*)\]\([^)]*\)`)
	mdCode   = regexp.MustCompile("(?s)```.*?```")
	mdInline = regexp.MustCompile("`([^`]*)`")
	mdMarks  = regexp.MustCompile(`[*_#>|]+`)
	spaces   = regexp.MustCompile(`\s+`)
	voiceTag = regexp.MustCompile(`(?mi)^\s*(?:\*\*)?voz(?:\*\*)?\s*:\s*(.+)$`)
)

// spoken is what of an agent's reply is read aloud: the «Voz:» line the
// voice note asks for, or else its first sentences, without the markdown
// that a speaker would spell out, at most about 300 characters.
func spoken(reply string) string {
	if m := voiceTag.FindStringSubmatch(reply); m != nil {
		return clean(m[1], 400)
	}
	return clean(reply, 300)
}

func clean(s string, max int) string {
	s = mdCode.ReplaceAllString(s, " ")
	s = mdLink.ReplaceAllString(s, "$1")
	s = mdInline.ReplaceAllString(s, "$1")
	s = mdMarks.ReplaceAllString(s, " ")
	s = strings.TrimSpace(spaces.ReplaceAllString(s, " "))
	if len(s) <= max {
		return s
	}
	// up to the last sentence end that fits
	cut := s[:max]
	if i := strings.LastIndexAny(cut, ".!?"); i > max/3 {
		return cut[:i+1]
	}
	if i := strings.LastIndex(cut, " "); i > 0 {
		cut = cut[:i]
	}
	return cut + "…"
}

// fold is a phrase as it is compared: lower case, no accents, no
// punctuation, single spaces. Speech to text writes "Ejemplo.com",
// "ejemplo punto com" or "ejemplo com" for the same site.
func fold(s string) string {
	repl := strings.NewReplacer("á", "a", "é", "e", "í", "i", "ó", "o", "ú", "u", "ü", "u", "ñ", "n")
	s = repl.Replace(strings.ToLower(s))
	var b strings.Builder
	for _, r := range s {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			b.WriteRune(r)
		default:
			b.WriteRune(' ')
		}
	}
	return strings.Join(strings.Fields(b.String()), " ")
}

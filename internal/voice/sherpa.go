package voice

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/bzip2"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// Sherpa runs speech to text and text to speech on this node with
// sherpa-onnx (github.com/k2-fsa/sherpa-onnx): Whisper to understand, a
// Piper voice to speak, both ONNX models run by its command line programs.
// No dependency of the core: the programs are installed under the module's
// folder, as cloudflared is, from the project's own builds on PyPI
// (sherpa-onnx-bin: a wheel is a zip, nothing of Python is needed), and
// the models from the project's GitHub releases. Each request is one run
// of a program, which loads its model again: a second or two on a small
// node, and nothing held in memory between requests, which a speaker that
// is talked to a few times a day is better served by than a resident
// server holding a gigabyte.
type Sherpa struct {
	Dir      string // modules/voice: bin/, models/
	Language string // "es"
	Threads  int
	// Whisper is the model size: tiny, base, small (the default), medium.
	Whisper string
	// Voice is the Piper voice, as sherpa-onnx names its package
	// (vits-piper-es_ES-davefx-medium).
	Voice string
}

func (s *Sherpa) bin(name string) string { return filepath.Join(s.Dir, "bin", name) }
func (s *Sherpa) threads() string {
	if s.Threads > 0 {
		return strconv.Itoa(s.Threads)
	}
	n := runtime.NumCPU() / 2
	if n < 1 {
		n = 1
	}
	return strconv.Itoa(n)
}

func (s *Sherpa) whisper() string {
	if s.Whisper == "" {
		return "small"
	}
	return s.Whisper
}

func (s *Sherpa) voice() string {
	if s.Voice == "" {
		return DefaultVoice
	}
	return s.Voice
}

// DefaultVoice is a Spanish (Spain) voice of Piper's, medium quality.
const DefaultVoice = "vits-piper-es_ES-davefx-medium"

func (s *Sherpa) whisperDir() string {
	return filepath.Join(s.Dir, "models", "sherpa-onnx-whisper-"+s.whisper())
}
func (s *Sherpa) voiceDir() string { return filepath.Join(s.Dir, "models", s.voice()) }

// run runs a program with its output in a file: a pipe is not handed to
// exec.Cmd anywhere in the house (AGENTS.md), and what it printed is read
// once it has ended.
func (s *Sherpa) run(ctx context.Context, name string, args ...string) (string, error) {
	out, err := os.CreateTemp("", "sherpa-*.log")
	if err != nil {
		return "", err
	}
	defer os.Remove(out.Name())
	defer out.Close()
	cmd := exec.CommandContext(ctx, s.bin(name), args...)
	cmd.Stdout, cmd.Stderr = out, out
	cmd.Dir = s.Dir
	err = cmd.Run()
	b, _ := os.ReadFile(out.Name())
	if err != nil {
		tail := string(b)
		if len(tail) > 600 {
			tail = tail[len(tail)-600:]
		}
		return "", fmt.Errorf("%s: %v: %s", name, err, strings.TrimSpace(tail))
	}
	return string(b), nil
}

// Transcribe implements STT.
func (s *Sherpa) Transcribe(ctx context.Context, pcm []byte) (string, error) {
	f, err := os.CreateTemp("", "voice-*.wav")
	if err != nil {
		return "", err
	}
	defer os.Remove(f.Name())
	f.Write(wavHeader(16000, len(pcm)))
	f.Write(pcm)
	f.Close()
	d, m := s.whisperDir(), s.whisper()
	out, err := s.run(ctx, "sherpa-onnx-offline",
		"--whisper-encoder="+filepath.Join(d, m+"-encoder.int8.onnx"),
		"--whisper-decoder="+filepath.Join(d, m+"-decoder.int8.onnx"),
		"--tokens="+filepath.Join(d, m+"-tokens.txt"),
		"--whisper-language="+s.lang(), "--whisper-task=transcribe",
		"--num-threads="+s.threads(), f.Name())
	if err != nil {
		return "", err
	}
	return parseTranscript(out)
}

func (s *Sherpa) lang() string {
	if s.Language == "" {
		return "es"
	}
	return s.Language
}

// parseTranscript finds the result in what sherpa-onnx-offline printed: it
// logs its configuration first, then per file its name and a JSON object
// whose "text" is the transcript.
func parseTranscript(out string) (string, error) {
	lines := strings.Split(out, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		l := strings.TrimSpace(lines[i])
		if !strings.HasPrefix(l, "{") {
			continue
		}
		var r struct {
			Text *string `json:"text"`
		}
		if json.Unmarshal([]byte(l), &r) == nil && r.Text != nil {
			return strings.TrimSpace(*r.Text), nil
		}
	}
	return "", errors.New("sherpa-onnx-offline printed no result")
}

// Speak implements TTS.
func (s *Sherpa) Speak(ctx context.Context, text string) ([]byte, error) {
	f, err := os.CreateTemp("", "voice-*.wav")
	if err != nil {
		return nil, err
	}
	f.Close()
	defer os.Remove(f.Name())
	d := s.voiceDir()
	model := strings.TrimPrefix(s.voice(), "vits-piper-") + ".onnx"
	_, err = s.run(ctx, "sherpa-onnx-offline-tts",
		"--vits-model="+filepath.Join(d, model),
		"--vits-tokens="+filepath.Join(d, "tokens.txt"),
		"--vits-data-dir="+filepath.Join(d, "espeak-ng-data"),
		"--num-threads="+s.threads(),
		"--output-filename="+f.Name(), text)
	if err != nil {
		return nil, err
	}
	return os.ReadFile(f.Name())
}

func wavHeader(rate, n int) []byte {
	b := make([]byte, 44)
	copy(b, "RIFF")
	put32(b[4:], uint32(36+n))
	copy(b[8:], "WAVEfmt ")
	put32(b[16:], 16)
	b[20], b[22] = 1, 1
	put32(b[24:], uint32(rate))
	put32(b[28:], uint32(rate*2))
	b[32], b[34] = 2, 16
	copy(b[36:], "data")
	put32(b[40:], uint32(n))
	return b
}

func put32(b []byte, v uint32) {
	b[0], b[1], b[2], b[3] = byte(v), byte(v>>8), byte(v>>16), byte(v>>24)
}

// Installed says the programs and both models are where they run from.
func (s *Sherpa) Installed() bool {
	for _, p := range []string{
		s.bin("sherpa-onnx-offline"), s.bin("sherpa-onnx-offline-tts"),
		filepath.Join(s.whisperDir(), s.whisper()+"-tokens.txt"),
		filepath.Join(s.voiceDir(), "tokens.txt"),
	} {
		if _, err := os.Stat(p); err != nil {
			return false
		}
	}
	return true
}

// Sources are where Install fetches from; tests point them at a server of
// their own.
type Sources struct {
	PyPI   string // https://pypi.org/pypi
	Models string // https://github.com/k2-fsa/sherpa-onnx/releases/download
	Client *http.Client
}

// DefaultSources are the projects' own.
var DefaultSources = Sources{PyPI: "https://pypi.org/pypi", Models: "https://github.com/k2-fsa/sherpa-onnx/releases/download"}

// Install fetches what is missing: the programs from the sherpa-onnx-bin
// wheel for this machine, checked against the digest PyPI publishes, and
// the two models. Nothing that is already there is fetched again.
func (s *Sherpa) Install(ctx context.Context, src Sources, progress func(string)) error {
	if progress == nil {
		progress = func(string) {}
	}
	c := src.Client
	if c == nil {
		c = &http.Client{Timeout: 30 * time.Minute}
	}
	if _, err := os.Stat(s.bin("sherpa-onnx-offline-tts")); err != nil {
		progress("downloading sherpa-onnx's programs")
		if err := s.installBin(ctx, c, src.PyPI); err != nil {
			return err
		}
	}
	if _, err := os.Stat(filepath.Join(s.whisperDir(), s.whisper()+"-tokens.txt")); err != nil {
		progress("downloading Whisper " + s.whisper())
		if err := fetchTarBz2(ctx, c, src.Models+"/asr-models/sherpa-onnx-whisper-"+s.whisper()+".tar.bz2", filepath.Join(s.Dir, "models"), func(name string) bool {
			// only what is run: the int8 models and the tokens, not the
			// float ones (twice the size) nor the test files
			return strings.Contains(name, ".int8.onnx") || strings.HasSuffix(name, "-tokens.txt")
		}); err != nil {
			return fmt.Errorf("whisper: %w", err)
		}
	}
	if _, err := os.Stat(filepath.Join(s.voiceDir(), "tokens.txt")); err != nil {
		progress("downloading the voice " + s.voice())
		if err := fetchTarBz2(ctx, c, src.Models+"/tts-models/"+s.voice()+".tar.bz2", filepath.Join(s.Dir, "models"), nil); err != nil {
			return fmt.Errorf("voice: %w", err)
		}
	}
	return nil
}

func wheelTag() (string, error) {
	switch runtime.GOARCH {
	case "amd64":
		return "manylinux2014_x86_64", nil
	case "arm64":
		return "manylinux2014_aarch64", nil
	}
	return "", fmt.Errorf("no sherpa-onnx build for %s", runtime.GOARCH)
}

func (s *Sherpa) installBin(ctx context.Context, c *http.Client, pypi string) error {
	tag, err := wheelTag()
	if err != nil {
		return err
	}
	var meta struct {
		URLs []struct {
			Filename string            `json:"filename"`
			URL      string            `json:"url"`
			Digests  map[string]string `json:"digests"`
		} `json:"urls"`
	}
	if err := getJSON(ctx, c, pypi+"/sherpa-onnx-bin/json", &meta); err != nil {
		return err
	}
	for _, u := range meta.URLs {
		if !strings.HasSuffix(u.Filename, tag+".whl") {
			continue
		}
		body, err := get(ctx, c, u.URL)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(body)
		if want := u.Digests["sha256"]; want == "" || hex.EncodeToString(sum[:]) != want {
			return fmt.Errorf("%s: its sha256 is not the one PyPI publishes", u.Filename)
		}
		zr, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
		if err != nil {
			return err
		}
		dir := filepath.Join(s.Dir, "bin")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
		n := 0
		for _, f := range zr.File {
			base := filepath.Base(f.Name)
			if !strings.Contains(f.Name, "/bin/") || (base != "sherpa-onnx-offline" && base != "sherpa-onnx-offline-tts") {
				continue
			}
			rc, err := f.Open()
			if err != nil {
				return err
			}
			data, err := io.ReadAll(rc)
			rc.Close()
			if err != nil {
				return err
			}
			tmp := filepath.Join(dir, base+".tmp")
			if err := os.WriteFile(tmp, data, 0o755); err != nil {
				return err
			}
			if err := os.Rename(tmp, filepath.Join(dir, base)); err != nil {
				return err
			}
			n++
		}
		if n != 2 {
			return fmt.Errorf("%s holds %d of the two programs", u.Filename, n)
		}
		return nil
	}
	return fmt.Errorf("sherpa-onnx-bin has no build for %s on PyPI", tag)
}

func get(ctx context.Context, c *http.Client, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: %s", url, resp.Status)
	}
	return io.ReadAll(resp.Body)
}

func getJSON(ctx context.Context, c *http.Client, url string, v any) error {
	b, err := get(ctx, c, url)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

// fetchTarBz2 unpacks an archive into dir as it downloads, keeping the
// entries keep says yes to (all with nil). Names that would land outside
// dir are refused, links are skipped: the archive is the internet's.
func fetchTarBz2(ctx context.Context, c *http.Client, url, dir string, keep func(string) bool) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: %s", url, resp.Status)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	// unpacked beside where it goes, and moved there whole: a download cut
	// halfway leaves no folder that Installed would take for a model
	tmp, err := os.MkdirTemp(dir, ".unpack-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	tr := tar.NewReader(bzip2.NewReader(resp.Body))
	var top string
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		name := filepath.Clean(h.Name)
		if filepath.IsAbs(name) || name == ".." || strings.HasPrefix(name, "../") {
			return fmt.Errorf("%s: an entry outside the archive (%s)", url, h.Name)
		}
		if i := strings.IndexByte(name, '/'); i > 0 && top == "" {
			top = name[:i]
		}
		dst := filepath.Join(tmp, name)
		switch h.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(dst, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			if keep != nil && !keep(name) {
				continue
			}
			if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
				return err
			}
			f, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
			if err != nil {
				return err
			}
			if _, err := io.Copy(f, tr); err != nil {
				f.Close()
				return err
			}
			if err := f.Close(); err != nil {
				return err
			}
		}
	}
	if top == "" {
		return fmt.Errorf("%s: an archive without its folder", url)
	}
	final := filepath.Join(dir, top)
	os.RemoveAll(final)
	return os.Rename(filepath.Join(tmp, top), final)
}

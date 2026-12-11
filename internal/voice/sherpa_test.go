package voice

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Stand-ins for sherpa-onnx's two programs, shaped as the real ones print
// and write: the transcriber logs its configuration and then, after the
// file's name, one JSON line; the speaker writes the file it is told to.
const fakeOffline = `#!/bin/sh
echo "OfflineRecognizerConfig(feat_config=..., model_config=OfflineModelConfig(whisper=...))" >&2
for a in "$@"; do last=$a; done
echo "$last"
echo '{"lang": "", "emotion": "", "event": "", "text": " Hola, ¿qué tal va la web?", "timestamps": [], "tokens":[]}'
`

const fakeSpeaker = `#!/bin/sh
for a in "$@"; do case $a in --output-filename=*) out=${a#--output-filename=};; esac; done
printf 'RIFF....WAVE' > "$out"
echo "Elapsed seconds: 0.1" >&2
`

func tarBz2(t *testing.T, files map[string]string) []byte {
	if _, err := exec.LookPath("bzip2"); err != nil {
		t.Skip("no bzip2 to build the test archives with")
	}
	var tb bytes.Buffer
	tw := tar.NewWriter(&tb)
	for name, body := range files {
		tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg})
		tw.Write([]byte(body))
	}
	tw.Close()
	cmd := exec.Command("bzip2", "-c")
	cmd.Stdin = &tb
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestSherpaInstallsFromPyPIAndTheReleasesAndRuns(t *testing.T) {
	tag, err := wheelTag()
	if err != nil {
		t.Skip(err)
	}
	var wb bytes.Buffer
	zw := zip.NewWriter(&wb)
	for name, body := range map[string]string{
		"sherpa_onnx_bin-2.0.4.data/data/bin/sherpa-onnx-offline":     fakeOffline,
		"sherpa_onnx_bin-2.0.4.data/data/bin/sherpa-onnx-offline-tts": fakeSpeaker,
		"sherpa_onnx_bin-2.0.4.data/data/bin/sherpa-onnx-other":       "not wanted",
	} {
		w, _ := zw.Create(name)
		w.Write([]byte(body))
	}
	zw.Close()
	wheel := wb.Bytes()
	sum := sha256.Sum256(wheel)
	asr := tarBz2(t, map[string]string{
		"sherpa-onnx-whisper-small/small-encoder.int8.onnx": "e",
		"sherpa-onnx-whisper-small/small-decoder.int8.onnx": "d",
		"sherpa-onnx-whisper-small/small-encoder.onnx":      "big, not wanted",
		"sherpa-onnx-whisper-small/small-tokens.txt":        "t",
	})
	tts := tarBz2(t, map[string]string{
		"vits-piper-es_ES-davefx-medium/es_ES-davefx-medium.onnx": "m",
		"vits-piper-es_ES-davefx-medium/tokens.txt":               "t",
		"vits-piper-es_ES-davefx-medium/espeak-ng-data/phontab":   "p",
	})
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/pypi/sherpa-onnx-bin/json":
			json.NewEncoder(w).Encode(map[string]any{"urls": []map[string]any{
				{"filename": "sherpa_onnx_bin-2.0.4-py3-none-win_amd64.whl", "url": srv.URL + "/nope", "digests": map[string]string{"sha256": "x"}},
				{"filename": "sherpa_onnx_bin-2.0.4-py3-none-" + tag + ".whl", "url": srv.URL + "/wheel", "digests": map[string]string{"sha256": hex.EncodeToString(sum[:])}},
			}})
		case "/wheel":
			w.Write(wheel)
		case "/models/asr-models/sherpa-onnx-whisper-small.tar.bz2":
			w.Write(asr)
		case "/models/tts-models/vits-piper-es_ES-davefx-medium.tar.bz2":
			w.Write(tts)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	s := &Sherpa{Dir: t.TempDir()}
	if s.Installed() {
		t.Fatal("installed before anything was fetched")
	}
	var steps []string
	if err := s.Install(context.Background(), Sources{PyPI: srv.URL + "/pypi", Models: srv.URL + "/models"}, func(l string) { steps = append(steps, l) }); err != nil {
		t.Fatal(err)
	}
	if !s.Installed() || len(steps) != 3 {
		t.Fatalf("installed %v after %q", s.Installed(), steps)
	}
	if _, err := os.Stat(filepath.Join(s.whisperDir(), "small-encoder.onnx")); err == nil {
		t.Error("the float model was kept")
	}
	if _, err := os.Stat(s.bin("sherpa-onnx-other")); err == nil {
		t.Error("a program not run was kept")
	}
	steps = nil
	if err := s.Install(context.Background(), Sources{PyPI: srv.URL + "/gone", Models: srv.URL + "/gone"}, func(l string) { steps = append(steps, l) }); err != nil || len(steps) != 0 {
		t.Fatalf("a second install fetched again: %v %q", err, steps)
	}

	text, err := s.Transcribe(context.Background(), make([]byte, 32000))
	if err != nil || text != "Hola, ¿qué tal va la web?" {
		t.Fatalf("transcript %q, %v", text, err)
	}
	wav, err := s.Speak(context.Background(), "Está todo en verde.")
	if err != nil || !strings.HasPrefix(string(wav), "RIFF") {
		t.Fatalf("speech %q, %v", wav, err)
	}
}

func TestSherpaRefusesAWheelPyPIDoesNotVouchFor(t *testing.T) {
	tag, err := wheelTag()
	if err != nil {
		t.Skip(err)
	}
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/pypi/sherpa-onnx-bin/json" {
			json.NewEncoder(w).Encode(map[string]any{"urls": []map[string]any{
				{"filename": "x-" + tag + ".whl", "url": srv.URL + "/wheel", "digests": map[string]string{"sha256": strings.Repeat("0", 64)}},
			}})
			return
		}
		w.Write([]byte("PK tampered"))
	}))
	defer srv.Close()
	s := &Sherpa{Dir: t.TempDir()}
	err = s.Install(context.Background(), Sources{PyPI: srv.URL + "/pypi", Models: srv.URL}, nil)
	if err == nil || !strings.Contains(err.Error(), "sha256") {
		t.Fatalf("a wheel with the wrong digest: %v", err)
	}
}

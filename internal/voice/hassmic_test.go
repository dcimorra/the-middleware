package voice

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
)

var sigWake = syscall.SIGUSR1 // the PC build of hassmic's wake word

// runHassmic starts the Echo's daemon built for the PC, keyed, dialing
// server; see internal/esphome/hassmic_test.go.
func runHassmic(t *testing.T, repo, key, server string) *os.Process {
	bin := filepath.Join(repo, "build", "hassmic-host")
	if _, err := os.Stat(bin); err != nil {
		t.Skipf("no %s: %v", bin, err)
	}
	dir := t.TempDir()
	st := filepath.Join(dir, "st")
	os.MkdirAll(st, 0o755)
	os.WriteFile(filepath.Join(dir, "settings"), []byte("3 9 4.00 0 1 1 0 en\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "play.raw"), nil, 0o644)
	os.WriteFile(filepath.Join(st, "addrs"), []byte("127.0.0.1\n"), 0o644)
	os.WriteFile(filepath.Join(st, "api_key"), []byte(key+"\n"), 0o600)
	l, _ := net.Listen("tcp", "127.0.0.1:0")
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()
	cmd := exec.Command(bin, "-P", "esphome", "-p", fmt.Sprint(port), "-n", "Echo Dot", "-L", "-W", "0", "-O", server)
	cmd.Env = append(os.Environ(),
		"HASSMIC_STATE="+st, "HASSMIC_SETTINGS="+filepath.Join(dir, "settings"),
		"HASSMIC_CAP="+filepath.Join(repo, "testdata", "alexa_espeak.raw"),
		"HASSMIC_PLAY="+filepath.Join(dir, "play.raw"), "HASSMIC_MDNS_FILE="+filepath.Join(st, "mdns"),
		"HASSMIC_ARB_ADDR=127.255.255.255", "HASSMIC_MODELS="+filepath.Join(st, "models"),
		"HASSMIC_ADB_OPEN="+filepath.Join(st, "adb"), "HASSMIC_LUX="+filepath.Join(st, "lux"),
		"HASSMIC_FAKE_ADDRS="+filepath.Join(st, "addrs"), "HASSMIC_FAKE_COUNTRY="+filepath.Join(st, "country"),
		"HASSMIC_FAKE_WIFI="+filepath.Join(st, "rx"), "HASSMIC_CLOCK_SYNCED=0")
	logPath := filepath.Join(dir, "hassmic.log")
	logf, _ := os.Create(logPath)
	cmd.Stdout, cmd.Stderr = logf, logf
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cmd.Process.Kill()
		cmd.Wait()
		logf.Close()
		if t.Failed() {
			b, _ := os.ReadFile(logPath)
			t.Logf("hassmic's log:\n%s", b)
		}
	})
	return cmd.Process
}

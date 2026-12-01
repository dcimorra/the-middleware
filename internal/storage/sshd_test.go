package storage

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"testing"
	"time"
)

// TestSSHProtocolsAgainstARealSSHD runs SFTP, SCP and rsync through the
// machine's OpenSSH against an sshd of the test's own, started as the
// test's user on a free port, with the key the house made installed: what
// a storage box does, without one. Skipped where sshd, ssh or rsync are
// missing, unless STORAGE_SSHD=1 (CI installs them) says it must run.
func TestSSHProtocolsAgainstARealSSHD(t *testing.T) {
	need := os.Getenv("STORAGE_SSHD") == "1"
	skip := func(why string) {
		if need {
			t.Fatal(why)
		}
		t.Skip(why)
	}
	sshd, err := exec.LookPath("sshd")
	if err != nil {
		if _, e := os.Stat("/usr/sbin/sshd"); e == nil {
			sshd = "/usr/sbin/sshd"
		} else {
			skip("no sshd here")
		}
	}
	for _, b := range []string{"ssh", "sftp", "scp", "rsync"} {
		if _, err := exec.LookPath(b); err != nil {
			skip("no " + b + " here")
		}
	}
	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	hostKey, _, err := NewKey("host")
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(dir, "host_key"), hostKey, 0o600)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	auth := filepath.Join(dir, "authorized_keys")
	conf := fmt.Sprintf(`Port %d
ListenAddress 127.0.0.1
HostKey %s
AuthorizedKeysFile %s
PasswordAuthentication no
KbdInteractiveAuthentication no
StrictModes no
PidFile none
Subsystem sftp internal-sftp
AllowUsers %s
`, port, filepath.Join(dir, "host_key"), auth, me.Username)
	os.WriteFile(filepath.Join(dir, "sshd_config"), []byte(conf), 0o600)
	cmd := exec.Command(sshd, "-D", "-e", "-f", filepath.Join(dir, "sshd_config"))
	logf, _ := os.Create(filepath.Join(dir, "sshd.log"))
	cmd.Stdout, cmd.Stderr = logf, logf
	if err := cmd.Start(); err != nil {
		skip("sshd does not start: " + err.Error())
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	for i := 0; i < 50; i++ {
		if c, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port)); err == nil {
			c.Close()
			break
		}
		time.Sleep(100 * time.Millisecond)
	}

	st, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	for _, p := range []string{SFTP, SCP, Rsync} {
		t.Run(p, func(t *testing.T) {
			// An absolute folder: the test user's own home is not the test's.
			v, err := st.Save(Destination{Name: "box-" + p, Protocol: p, Host: "127.0.0.1", Port: port, User: me.Username, Path: filepath.Join(home, p, "backups")})
			if err != nil {
				t.Fatal(err)
			}
			f, _ := os.OpenFile(auth, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
			f.WriteString(v.PublicKey + "\n")
			f.Close()
			b, err := st.Open(v.Name)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			lines := Test(ctx, b)
			if Failed(lines) {
				log, _ := os.ReadFile(filepath.Join(dir, "sshd.log"))
				t.Fatalf("%+v\nsshd said:\n%s", lines, log)
			}
			lifecycle(t, b)
			if _, err := os.Stat(filepath.Join(home, p, "backups", "shop.example", "db")); err != nil {
				t.Fatalf("not where the destination says: %v", err)
			}
		})
	}
	// A key the server does not know is refused, and said so.
	v, _ := st.Save(Destination{Name: "stranger", Protocol: SFTP, Host: "127.0.0.1", Port: port, User: me.Username})
	b, _ := st.Open(v.Name)
	if lines := Test(context.Background(), b); !Failed(lines) {
		t.Fatalf("a key never installed was let in: %+v", lines)
	}
}

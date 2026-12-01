package storage

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/textproto"
	"os"
	"path"
	"strconv"
	"strings"
	"time"
)

// ftpBackend is FTP, FTPS with AUTH TLS, and implicit FTPS, written here:
// a control connection per operation, passive data connections (EPSV,
// then PASV), binary mode, and the data channel under TLS too (PROT P),
// with the control's TLS session resumed on it, which most FTPS servers
// require (vsftpd's require_ssl_reuse) and refuse a fresh handshake
// without.
type ftpBackend struct {
	d Destination
	// Dial is for tests.
	Dial func(ctx context.Context, network, addr string) (net.Conn, error)
	// TLS is for tests (a server with its own certificate).
	TLS *tls.Config
}

type ftpConn struct {
	c    net.Conn
	tp   *textproto.Conn
	tls  *tls.Config
	host string
	dial func(ctx context.Context, network, addr string) (net.Conn, error)
	priv bool
}

func (f *ftpBackend) dial(ctx context.Context) (*ftpConn, error) {
	dial := f.Dial
	if dial == nil {
		d := &net.Dialer{Timeout: 20 * time.Second}
		dial = d.DialContext
	}
	host := strings.Trim(f.d.Host, "[]")
	addr := net.JoinHostPort(host, strconv.Itoa(f.d.PortOrDefault()))
	c, err := dial(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	cfg := f.TLS
	if cfg == nil {
		cfg = &tls.Config{ServerName: host}
	}
	cfg = cfg.Clone()
	if cfg.ServerName == "" {
		cfg.ServerName = host
	}
	// The data channel resumes the control's session: the cache is keyed
	// by ServerName, the same for both (without it the key is the address,
	// and a data port is another address, so nothing was ever resumed).
	if cfg.ClientSessionCache == nil {
		cfg.ClientSessionCache = tls.NewLRUClientSessionCache(4)
	}
	// TLS 1.2: vsftpd (and others built on OpenSSL that turn tickets off)
	// sends no session ticket in 1.3, so a 1.3 data channel can never
	// resume and the server refuses every transfer with "522 session
	// reuse required". Found against a real vsftpd; 1.2 resumes there.
	cfg.MaxVersion = tls.VersionTLS12
	if f.d.Protocol == FTPSImplicit {
		tc := tls.Client(c, cfg)
		if err := tc.HandshakeContext(ctx); err != nil {
			c.Close()
			return nil, fmt.Errorf("tls: %w", err)
		}
		c = tc
	}
	fc := &ftpConn{c: c, tp: textproto.NewConn(c), tls: cfg, host: host, dial: dial}
	if dl, ok := ctx.Deadline(); ok {
		_ = c.SetDeadline(dl)
	} else {
		_ = c.SetDeadline(time.Now().Add(time.Hour))
	}
	if _, _, err := fc.tp.ReadResponse(220); err != nil {
		fc.close()
		return nil, err
	}
	if f.d.Protocol == FTPS {
		if _, err := fc.cmd(234, "AUTH TLS"); err != nil {
			fc.close()
			return nil, fmt.Errorf("the server would not start TLS: %w", err)
		}
		tc := tls.Client(c, cfg)
		if err := tc.HandshakeContext(ctx); err != nil {
			c.Close()
			return nil, fmt.Errorf("tls: %w", err)
		}
		fc.c, fc.tp = tc, textproto.NewConn(tc)
	}
	code, msg, err := fc.cmdAny("USER " + f.d.User)
	if err != nil {
		fc.close()
		return nil, err
	}
	if code == 331 {
		code, msg, err = fc.cmdAny("PASS " + f.d.Password)
		if err != nil {
			fc.close()
			return nil, err
		}
	}
	if code != 230 && code != 202 {
		fc.close()
		return nil, fmt.Errorf("sign-in refused: %d %s", code, msg)
	}
	if f.d.Protocol != FTP {
		if _, err := fc.cmd(200, "PBSZ 0"); err != nil {
			fc.close()
			return nil, err
		}
		if _, err := fc.cmd(200, "PROT P"); err != nil {
			fc.close()
			return nil, err
		}
		fc.priv = true
	}
	if _, err := fc.cmd(200, "TYPE I"); err != nil {
		fc.close()
		return nil, err
	}
	return fc, nil
}

func (c *ftpConn) close() {
	_ = c.tp.PrintfLine("QUIT")
	c.c.Close()
}

// cmd sends a command and expects a reply in the class of code (2xx for
// 200, 3xx for 300…), or exactly code when it is not a round hundred.
func (c *ftpConn) cmd(code int, line string) (string, error) {
	got, msg, err := c.cmdAny(line)
	if err != nil {
		return "", err
	}
	if (code%100 == 0 && got/100 == code/100) || got == code {
		return msg, nil
	}
	return msg, &ftpError{Code: got, Msg: msg, Cmd: strings.Fields(line)[0]}
}

func (c *ftpConn) cmdAny(line string) (int, string, error) {
	if err := c.tp.PrintfLine("%s", line); err != nil {
		return 0, "", err
	}
	return c.tp.ReadResponse(0)
}

type ftpError struct {
	Code int
	Msg  string
	Cmd  string
}

func (e *ftpError) Error() string { return fmt.Sprintf("%s: %d %s", e.Cmd, e.Code, e.Msg) }

// data opens a passive data connection and sends the command that uses
// it; the caller reads or writes it, closes it and calls done.
func (c *ftpConn) data(ctx context.Context, line string) (net.Conn, error) {
	addr, err := c.passive()
	if err != nil {
		return nil, err
	}
	dc, err := c.dial(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	if dl, ok := ctx.Deadline(); ok {
		_ = dc.SetDeadline(dl)
	}
	code, msg, err := c.cmdAny(line)
	if err != nil {
		dc.Close()
		return nil, err
	}
	if code != 125 && code != 150 {
		dc.Close()
		return nil, &ftpError{Code: code, Msg: msg, Cmd: strings.Fields(line)[0]}
	}
	if c.priv {
		tc := tls.Client(dc, c.tls)
		if err := tc.HandshakeContext(ctx); err != nil {
			dc.Close()
			return nil, fmt.Errorf("data channel tls: %w", err)
		}
		return tc, nil
	}
	return dc, nil
}

// done reads the reply that ends a transfer.
func (c *ftpConn) done() error {
	code, msg, err := c.tp.ReadResponse(0)
	if err != nil {
		return err
	}
	if code/100 != 2 {
		return &ftpError{Code: code, Msg: msg, Cmd: "transfer"}
	}
	return nil
}

// passive asks for a data port: EPSV first (the address is the control's,
// which a server behind NAT gets right where PASV's often does not).
func (c *ftpConn) passive() (string, error) {
	if code, msg, err := c.cmdAny("EPSV"); err == nil && code == 229 {
		i, j := strings.Index(msg, "(|||"), strings.LastIndex(msg, "|)")
		if i >= 0 && j > i+4 {
			if _, err := strconv.Atoi(msg[i+4 : j]); err == nil {
				return net.JoinHostPort(c.host, msg[i+4:j]), nil
			}
		}
	} else if err != nil {
		return "", err
	}
	msg, err := c.cmd(227, "PASV")
	if err != nil {
		return "", err
	}
	i, j := strings.Index(msg, "("), strings.Index(msg, ")")
	if i < 0 || j < i {
		return "", fmt.Errorf("PASV: cannot read %q", msg)
	}
	p := strings.Split(msg[i+1:j], ",")
	if len(p) != 6 {
		return "", fmt.Errorf("PASV: cannot read %q", msg)
	}
	hi, _ := strconv.Atoi(p[4])
	lo, _ := strconv.Atoi(p[5])
	// The address the server says is often its private one: the host
	// dialled for the control is the one that answers.
	return net.JoinHostPort(c.host, strconv.Itoa(hi*256+lo)), nil
}

func (f *ftpBackend) remote(dir, name string) string {
	return path.Join(join(f.d.Path, dir), name)
}

func (f *ftpBackend) Put(ctx context.Context, dir, name, src string) error {
	if err := checkArgs(dir, name); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	c, err := f.dial(ctx)
	if err != nil {
		return err
	}
	defer c.close()
	for _, d := range mkdirs(f.d.Path, dir) {
		_, _ = c.cmd(257, "MKD "+d) // there already is the usual answer
	}
	final := f.remote(dir, name)
	part := path.Join(path.Dir(final), "."+name+".part")
	dc, err := c.data(ctx, "STOR "+part)
	if err != nil {
		return err
	}
	_, err = io.Copy(dc, bufio.NewReaderSize(in, 64<<10))
	if cerr := closeData(dc); err == nil {
		err = cerr
	}
	if derr := c.done(); err == nil {
		err = derr
	}
	if err != nil {
		_, _ = c.cmd(250, "DELE "+part)
		return err
	}
	_, _ = c.cmd(250, "DELE "+final)
	if _, err := c.cmd(350, "RNFR "+part); err != nil {
		return err
	}
	_, err = c.cmd(250, "RNTO "+final)
	return err
}

// closeData ends a data connection; under TLS the close_notify is what
// tells the server the file is whole.
func closeData(c net.Conn) error {
	if tc, ok := c.(*tls.Conn); ok {
		_ = tc.CloseWrite()
	}
	return c.Close()
}

func (f *ftpBackend) Get(ctx context.Context, dir, name, dst string) error {
	if err := checkArgs(dir, name); err != nil {
		return err
	}
	c, err := f.dial(ctx)
	if err != nil {
		return err
	}
	defer c.close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	dc, err := c.data(ctx, "RETR "+f.remote(dir, name))
	if err != nil {
		out.Close()
		return err
	}
	_, err = io.Copy(out, dc)
	dc.Close()
	if derr := c.done(); err == nil {
		err = derr
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	return err
}

func (f *ftpBackend) List(ctx context.Context, dir string) ([]Entry, error) {
	if err := checkArgs(dir, ""); err != nil {
		return nil, err
	}
	c, err := f.dial(ctx)
	if err != nil {
		return nil, err
	}
	defer c.close()
	p := join(f.d.Path, dir)
	if p == "" {
		p = "."
	}
	// MLSD is the listing written for machines; a server without it
	// gets NLST and a SIZE per name.
	es, err := c.mlsd(ctx, p)
	var fe *ftpError
	if errors.As(err, &fe) && (fe.Code == 500 || fe.Code == 501 || fe.Code == 502 || fe.Code == 504) {
		es, err = c.nlst(ctx, p)
	}
	if errors.As(err, &fe) && fe.Code == 550 {
		return []Entry{}, nil // no such folder
	}
	if err != nil {
		return nil, err
	}
	return sortEntries(es), nil
}

func (c *ftpConn) readAll(ctx context.Context, line string) (string, error) {
	dc, err := c.data(ctx, line)
	if err != nil {
		return "", err
	}
	raw, err := io.ReadAll(io.LimitReader(dc, 32<<20))
	dc.Close()
	if derr := c.done(); err == nil {
		err = derr
	}
	return string(raw), err
}

func (c *ftpConn) mlsd(ctx context.Context, p string) ([]Entry, error) {
	raw, err := c.readAll(ctx, "MLSD "+p)
	if err != nil {
		return nil, err
	}
	var es []Entry
	for _, l := range strings.Split(raw, "\n") {
		l = strings.TrimRight(l, "\r")
		facts, name, ok := strings.Cut(l, " ")
		if !ok || name == "" {
			continue
		}
		e := Entry{Name: name, Size: -1}
		file := false
		for _, kv := range strings.Split(facts, ";") {
			k, v, _ := strings.Cut(kv, "=")
			switch strings.ToLower(k) {
			case "type":
				file = strings.EqualFold(v, "file")
			case "size":
				e.Size, _ = strconv.ParseInt(v, 10, 64)
			case "modify":
				e.MTime, _ = time.Parse("20060102150405", strings.SplitN(v, ".", 2)[0])
			}
		}
		if file {
			es = append(es, e)
		}
	}
	return es, nil
}

func (c *ftpConn) nlst(ctx context.Context, p string) ([]Entry, error) {
	raw, err := c.readAll(ctx, "NLST "+p)
	if err != nil {
		return nil, err
	}
	var es []Entry
	for _, l := range strings.Split(raw, "\n") {
		name := path.Base(strings.TrimRight(l, "\r"))
		if name == "" || name == "." || name == ".." {
			continue
		}
		msg, err := c.cmd(213, "SIZE "+path.Join(p, name))
		if err != nil {
			continue // a folder
		}
		n, _ := strconv.ParseInt(strings.TrimSpace(msg), 10, 64)
		es = append(es, Entry{Name: name, Size: n})
	}
	return es, nil
}

func (f *ftpBackend) Delete(ctx context.Context, dir, name string) error {
	if err := checkArgs(dir, name); err != nil {
		return err
	}
	c, err := f.dial(ctx)
	if err != nil {
		return err
	}
	defer c.close()
	_, err = c.cmd(250, "DELE "+f.remote(dir, name))
	var fe *ftpError
	if errors.As(err, &fe) && fe.Code == 550 {
		return nil
	}
	return err
}

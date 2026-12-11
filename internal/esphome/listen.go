package esphome

import (
	"context"
	"errors"
	"net"
	"time"
)

// Serve accepts devices that dial the house (ESPHome's
// `api: outgoing_connection:`, an Echo's OUTGOING) on l until ctx is done.
// Each link gets its handshake on a goroutine of its own, within 15
// seconds, keyed by keyFor; handle runs with the encrypted link and owns
// it from then on. A device the house has no key for is dropped before it
// is answered: the listener is on the internet, and whatever knocks there
// learns nothing but that the port is open.
func Serve(ctx context.Context, l net.Listener, keyFor func(name, mac string) ([32]byte, bool), handle func(*Conn), logf func(string, ...any)) error {
	stop := context.AfterFunc(ctx, func() { l.Close() })
	defer stop()
	for {
		nc, err := l.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				continue
			}
			return err
		}
		go func() {
			if tc, ok := nc.(*net.TCPConn); ok {
				tc.SetKeepAlive(true)
				tc.SetKeepAlivePeriod(30 * time.Second)
			}
			nc.SetDeadline(time.Now().Add(15 * time.Second))
			c, err := Accept(nc, keyFor)
			if err != nil {
				if logf != nil {
					logf("esphome: %s: %v", nc.RemoteAddr(), err)
				}
				nc.Close()
				return
			}
			nc.SetDeadline(time.Time{})
			handle(c)
		}()
	}
}

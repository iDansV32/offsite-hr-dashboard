package email

import (
	"context"
	"net"
	"time"
)

// smtpDialer is a small wrapper around net.Dialer used by
// smtpStdlibTransport. Kept in its own file so smtp.go reads as the
// SMTPMailer logic; the network plumbing lives next to it.
type smtpDialer struct {
	ctx     context.Context
	timeout time.Duration
}

func (d *smtpDialer) dial(addr string) (net.Conn, error) {
	nd := &net.Dialer{Timeout: d.timeout}
	return nd.DialContext(d.ctx, "tcp", addr)
}

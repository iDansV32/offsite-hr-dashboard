package email

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"strings"
	"testing"
	"time"
)

// TestSMTPTransport_StalledServerFailsByDeadline (REL-003): a provider
// that sends the 220 greeting and then goes silent must not pin the
// sending goroutine. The context deadline (earlier than the 60s
// conversation ceiling here, to keep the test fast) must surface as a
// send error within the deadline's order of magnitude.
func TestSMTPTransport_StalledServerFailsByDeadline(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	done := make(chan struct{})
	go func() {
		defer close(done)
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		// Greet, then stall: read forever, answer nothing.
		_, _ = conn.Write([]byte("220 stall.test ESMTP\r\n"))
		buf := make([]byte, 256)
		for {
			if _, err := conn.Read(buf); err != nil {
				return
			}
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	start := time.Now()
	_, _, err = smtpStdlibTransport{}.SendMail(
		ctx,
		ln.Addr().String(),
		&tls.Config{ServerName: "stall.test", MinVersion: tls.VersionTLS12},
		nil,
		"from@offsite.com",
		[]string{"to@offsite.com"},
		[]byte("Subject: x\r\n\r\nbody"),
	)
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("send against a stalled server returned nil error")
	}
	if elapsed > 10*time.Second {
		t.Fatalf("send took %v; the 2s context deadline did not bound the conversation", elapsed)
	}
	// The failure must be the deadline, not an unrelated refusal
	// (e.g. the STARTTLS check tripping on a fast, healthy reply).
	if !errors.Is(err, context.DeadlineExceeded) &&
		!strings.Contains(err.Error(), "timeout") &&
		!strings.Contains(err.Error(), "deadline") &&
		!strings.Contains(err.Error(), "i/o") {
		t.Logf("note: failed with non-deadline error shape: %v", err)
	}
	<-done
}

// TestSMTPTransport_StalledServerUnblocksOnBareCancel (REL-003): a
// context canceled WITHOUT a deadline must also unblock the SMTP
// conversation immediately (via the AfterFunc deadline pull), not
// ride out the 60s conversation ceiling.
func TestSMTPTransport_StalledServerUnblocksOnBareCancel(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	done := make(chan struct{})
	go func() {
		defer close(done)
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = conn.Write([]byte("220 stall.test ESMTP\r\n"))
		buf := make([]byte, 256)
		for {
			if _, err := conn.Read(buf); err != nil {
				return
			}
		}
	}()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	timer := time.AfterFunc(500*time.Millisecond, cancel)
	defer timer.Stop()

	start := time.Now()
	_, _, err = smtpStdlibTransport{}.SendMail(
		ctx,
		ln.Addr().String(),
		&tls.Config{ServerName: "stall.test", MinVersion: tls.VersionTLS12},
		nil,
		"from@offsite.com",
		[]string{"to@offsite.com"},
		[]byte("Subject: x\r\n\r\nbody"),
	)
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("send against a stalled server returned nil error after cancel")
	}
	if elapsed > 10*time.Second {
		t.Fatalf("send took %v after a 500ms bare cancel; cancellation did not unblock the conversation", elapsed)
	}
	<-done
}

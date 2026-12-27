package email

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"log/slog"
	"net"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeSMTP is just enough of an SMTP server to accept one message and
// record it. It offers no STARTTLS, like a local relay -- or like a real
// server whose advertisement someone on the path has stripped.
type fakeSMTP struct {
	addr     string
	mu       sync.Mutex
	commands []string
	data     string
	// replies answer a verb, or "." for the end of the message, in place of
	// the usual reply. An empty one hangs up instead.
	replies map[string]string
	// tls, when set, makes the server offer STARTTLS. secured is the
	// commands that came after the upgrade.
	tls     *tls.Config
	secured []string
}

// newFakeSMTP takes pairs of a verb and the reply to give it.
func newFakeSMTP(t *testing.T, replies ...string) *fakeSMTP {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	f := &fakeSMTP{addr: ln.Addr().String(), replies: map[string]string{}}
	for pair := range slices.Chunk(replies, 2) {
		f.replies[pair[0]] = pair[1]
	}
	f.listen(ln)
	return f
}

// newTLSFakeSMTP offers STARTTLS, and returns the pool that trusts its
// certificate.
func newTLSFakeSMTP(t *testing.T) (*fakeSMTP, *x509.CertPool) {
	t.Helper()
	https := httptest.NewTLSServer(nil)
	t.Cleanup(https.Close)
	roots := x509.NewCertPool()
	roots.AddCert(https.Certificate())

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	f := &fakeSMTP{addr: ln.Addr().String(), tls: &tls.Config{Certificates: https.TLS.Certificates, MinVersion: tls.VersionTLS12}}
	f.listen(ln)
	return f, roots
}

func (f *fakeSMTP) listen(ln net.Listener) {
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go f.serve(conn)
		}
	}()
}

func (f *fakeSMTP) serve(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	r := bufio.NewReader(conn)
	secure := false
	reply := func(s string) { _, _ = conn.Write([]byte(s + "\r\n")) }
	reply("220 fake ready")
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		cmd := strings.TrimRight(line, "\r\n")
		f.mu.Lock()
		f.commands = append(f.commands, cmd)
		if secure {
			f.secured = append(f.secured, cmd)
		}
		f.mu.Unlock()
		verb := strings.ToUpper(strings.SplitN(cmd, " ", 2)[0])
		if own, ok := f.replies[verb]; ok {
			if own == "" {
				return
			}
			reply(own)
			continue
		}
		switch verb {
		case "EHLO", "HELO":
			if f.tls != nil && !secure {
				reply("250-fake")
				reply("250 STARTTLS")
				continue
			}
			reply("250 fake")
		case "STARTTLS":
			reply("220 go ahead")
			conn = tls.Server(conn, f.tls)
			r = bufio.NewReader(conn)
			secure = true
		case "MAIL", "RCPT":
			reply("250 ok")
		case "DATA":
			reply("354 go ahead")
			var b strings.Builder
			for {
				l, err := r.ReadString('\n')
				if err != nil {
					return
				}
				if l == ".\r\n" {
					break
				}
				b.WriteString(l)
			}
			f.mu.Lock()
			f.data = b.String()
			f.mu.Unlock()
			own, ok := f.replies["."]
			switch {
			case !ok:
				reply("250 queued")
			case own == "":
				return
			default:
				reply(own)
			}
		case "QUIT":
			reply("221 bye")
			return
		default:
			reply("502 not implemented")
		}
	}
}

func (f *fakeSMTP) sender(t *testing.T, allowPlaintext bool) *SMTPSender {
	t.Helper()
	host, port, err := net.SplitHostPort(f.addr)
	require.NoError(t, err)
	return NewSMTPSender(&Config{SMTPHost: host, SMTPPort: port, From: "noreply@example.com", SMTPAllowPlaintext: allowPlaintext})
}

func (f *fakeSMTP) received() (commands []string, data string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.commands...), f.data
}

func ctx(t *testing.T) context.Context {
	c, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	return c
}

func TestSMTPSendsAMessage(t *testing.T) {
	f := newFakeSMTP(t)
	require.NoError(t, f.sender(t, true).Send(ctx(t), "user@example.com", "Hello", "the body"))

	_, data := f.received()
	assert.Contains(t, data, "To: user@example.com\r\n")
	assert.Contains(t, data, "Subject: Hello\r\n")
	assert.Contains(t, data, "the body")
}

// Once the server has accepted the message it is sent, however the goodbye
// goes: an error would have a caller that retries send it twice.
func TestSMTPAcceptedMessageIsSentHoweverTheSessionEnds(t *testing.T) {
	for name, tc := range map[string]struct {
		quit string
		logs string
	}{
		"the server hangs up":     {"", "quit: EOF"},
		"the server refuses QUIT": {"421 user@example.com: closing", "reply_code=421"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeSMTP(t, "QUIT", tc.quit)
			host, port, err := net.SplitHostPort(f.addr)
			require.NoError(t, err)
			var logs bytes.Buffer
			s, err := New(&Config{Backend: "smtp", SMTPHost: host, SMTPPort: port, From: "noreply@example.com", SMTPAllowPlaintext: true},
				slog.New(slog.NewTextHandler(&logs, nil)))
			require.NoError(t, err)

			require.NoError(t, s.Send(ctx(t), "user@example.com", "Hello", "the body"))
			commands, data := f.received()
			assert.Contains(t, data, "the body")
			assert.Contains(t, commands, "QUIT")
			assert.Contains(t, logs.String(), "level=INFO")
			assert.Contains(t, logs.String(), "stage=quit")
			assert.Contains(t, logs.String(), tc.logs)
			assert.NotContains(t, logs.String(), "user@example.com", "the log has no recipient, nor the server's words")
		})
	}
}

// Until the server says that it has the message, it may not: that is a
// failed send.
func TestSMTPReportsAMessageTheServerDidNotAccept(t *testing.T) {
	for name, reply := range map[string]string{"the server hangs up": "", "the server refuses it": "554 no"} {
		t.Run(name, func(t *testing.T) {
			f := newFakeSMTP(t, ".", reply)
			err := f.sender(t, true).Send(ctx(t), "user@example.com", "Hello", "the body")
			require.ErrorContains(t, err, "email: send via smtp")
			_, data := f.received()
			assert.Contains(t, data, "the body")
		})
	}
}

// Both constructors refuse a server that offers no STARTTLS, before a single
// header of the message is sent, unless the config allows plaintext.
func TestSMTPRefusesAPlaintextServerUnlessAllowed(t *testing.T) {
	for name, build := range map[string]func(t *testing.T, cfg *Config) Sender{
		"New": func(t *testing.T, cfg *Config) Sender {
			s, err := New(cfg, nil)
			require.NoError(t, err)
			return s
		},
		"NewSMTPSender": func(_ *testing.T, cfg *Config) Sender { return NewSMTPSender(cfg) },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeSMTP(t)
			host, port, err := net.SplitHostPort(f.addr)
			require.NoError(t, err)
			cfg := &Config{Backend: "smtp", SMTPHost: host, SMTPPort: port, From: "noreply@example.com"}
			const link = "https://example.com/reset#token=secret"

			err = build(t, cfg).Send(ctx(t), "user@example.com", "Reset", link)
			require.ErrorIs(t, err, ErrNoTLS)
			commands, data := f.received()
			assert.Empty(t, data, "nothing was sent")
			for _, c := range commands {
				assert.NotRegexp(t, `(?i)^(MAIL|RCPT|DATA)`, c)
			}

			cfg.SMTPAllowPlaintext = true
			require.NoError(t, build(t, cfg).Send(ctx(t), "user@example.com", "Reset", link))
			_, data = f.received()
			assert.Contains(t, data, link)
		})
	}
}

// With no setting at all, a server that offers STARTTLS is sent to, and the
// message goes only over the encrypted connection.
func TestSMTPSendsOverTLSByDefault(t *testing.T) {
	f, roots := newTLSFakeSMTP(t)
	s := f.sender(t, false)
	s.tlsConfig = &tls.Config{ServerName: s.host, RootCAs: roots, MinVersion: tls.VersionTLS12}
	require.NoError(t, s.Send(ctx(t), "user@example.com", "Reset", "the body"))

	_, data := f.received()
	assert.Contains(t, data, "the body")
	f.mu.Lock()
	defer f.mu.Unlock()
	assert.Contains(t, f.secured, "RCPT TO:<user@example.com>")
}

// Allowing plaintext is for a server that offers no TLS: one that offers it
// with a certificate nobody vouches for is still refused.
func TestSMTPRefusesAnUntrustedCertificate(t *testing.T) {
	f, _ := newTLSFakeSMTP(t)
	for _, allowPlaintext := range []bool{false, true} {
		err := f.sender(t, allowPlaintext).Send(ctx(t), "user@example.com", "Reset", "the body")
		require.ErrorContains(t, err, "email: starttls")
	}
	_, data := f.received()
	assert.Empty(t, data, "nothing was sent")
}

// A subject carries text a user chose (an inviter's name). A line break in
// it must not start a header of its own.
func TestSMTPSubjectCannotInjectHeaders(t *testing.T) {
	f := newFakeSMTP(t)
	require.NoError(t, f.sender(t, true).Send(ctx(t), "user@example.com",
		"Mallory\r\nContent-Type: text/html\r\nX-Injected: yes invited you", "body"))

	_, data := f.received()
	headers := strings.SplitN(data, "\r\n\r\n", 2)[0]
	assert.NotContains(t, headers, "\r\nX-Injected:")
	assert.NotContains(t, headers, "\r\nContent-Type: text/html")
}

func TestSMTPRefusesAnAddressWithALineBreak(t *testing.T) {
	f := newFakeSMTP(t)
	err := f.sender(t, true).Send(ctx(t), "user@example.com\r\nBcc: victim@example.com", "Hi", "body")
	require.ErrorIs(t, err, ErrHeaderInjection)
	commands, _ := f.received()
	assert.Empty(t, commands, "refused before connecting")
}

// silentSMTP accepts one connection and never greets on it. The connection
// is released when the test ends.
func silentSMTP(t *testing.T) (host, port string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	release := make(chan struct{})
	t.Cleanup(func() {
		close(release)
		_ = ln.Close()
	})
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		<-release
	}()
	host, port, _ = net.SplitHostPort(ln.Addr().String())
	return host, port
}

// A mail server that can't be reached is an error, not a silent drop.
func TestSMTPReportsAServerItCannotReach(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	host, port, _ := net.SplitHostPort(ln.Addr().String())
	require.NoError(t, ln.Close()) // nothing listens there now

	err = NewSMTPSender(&Config{SMTPHost: host, SMTPPort: port, From: "noreply@example.com"}).Send(ctx(t), "user@example.com", "Hi", "body")
	require.ErrorContains(t, err, "email: dial")
}

// A server that stops answering costs the caller's deadline, not forever.
func TestSMTPHonoursTheContextDeadline(t *testing.T) {
	host, port := silentSMTP(t)
	c, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	err := NewSMTPSender(&Config{SMTPHost: host, SMTPPort: port, From: "noreply@example.com"}).Send(c, "user@example.com", "Hi", "body")
	require.Error(t, err)
}

// stallingSMTP greets, reads the client's first command, then stops
// answering. underway is closed once that command has arrived: the dial and
// the greeting are done, so the conversation is under way.
func stallingSMTP(t *testing.T) (host, port string, underway <-chan struct{}) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	release := make(chan struct{})
	started := make(chan struct{})
	t.Cleanup(func() {
		close(release)
		_ = ln.Close()
	})
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		if _, err := conn.Write([]byte("220 localhost ESMTP\r\n")); err != nil {
			return
		}
		if _, err := bufio.NewReader(conn).ReadString('\n'); err != nil {
			return
		}
		close(started)
		<-release
	}()
	host, port, _ = net.SplitHostPort(ln.Addr().String())
	return host, port, started
}

// Cancelling the context ends a conversation already under way, with no
// deadline to fall back on: the connection is closed under the client.
func TestSMTPCancellingTheContextEndsTheConversation(t *testing.T) {
	host, port, underway := stallingSMTP(t)
	c, cancel := context.WithCancel(context.Background())
	defer cancel()

	result := make(chan error, 1)
	go func() {
		result <- NewSMTPSender(&Config{SMTPHost: host, SMTPPort: port, From: "noreply@example.com"}).Send(c, "user@example.com", "Hi", "body")
	}()
	// Guards against hanging forever, if Send fails before the server sees a
	// command or ignores the cancellation; the test never waits on them when
	// the code is right.
	select {
	case <-underway:
	case err := <-result:
		t.Fatalf("Send returned before the conversation was under way: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("the server never received a command")
	}
	cancel()
	select {
	case err := <-result:
		require.Error(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("Send kept waiting on a cancelled context")
	}
}

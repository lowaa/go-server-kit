package email

import (
	"bufio"
	"context"
	"net"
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
	// replies answer a verb in place of the usual reply.
	replies map[string]string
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
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go f.serve(conn)
		}
	}()
	return f
}

func (f *fakeSMTP) serve(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	r := bufio.NewReader(conn)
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
		f.mu.Unlock()
		verb := strings.ToUpper(strings.SplitN(cmd, " ", 2)[0])
		if own, ok := f.replies[verb]; ok {
			reply(own)
			continue
		}
		switch verb {
		case "EHLO", "HELO":
			reply("250 fake")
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
			reply("250 queued")
		case "QUIT":
			reply("221 bye")
			return
		default:
			reply("502 not implemented")
		}
	}
}

func (f *fakeSMTP) sender(t *testing.T, requireTLS bool) *SMTPSender {
	t.Helper()
	host, port, err := net.SplitHostPort(f.addr)
	require.NoError(t, err)
	s := NewSMTPSender(host, port, "", "", "noreply@example.com")
	s.requireTLS = requireTLS
	return s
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
	require.NoError(t, f.sender(t, false).Send(ctx(t), "user@example.com", "Hello", "the body"))

	_, data := f.received()
	assert.Contains(t, data, "To: user@example.com\r\n")
	assert.Contains(t, data, "Subject: Hello\r\n")
	assert.Contains(t, data, "the body")
}

// Requiring TLS means refusing a server that does not offer it, before a
// single header of the message is sent.
func TestSMTPRequiringTLSRefusesAPlaintextServer(t *testing.T) {
	f := newFakeSMTP(t)
	err := f.sender(t, true).Send(ctx(t), "user@example.com", "Reset", "https://example.com/reset#token=secret")
	require.ErrorIs(t, err, ErrNoTLS)

	commands, data := f.received()
	assert.Empty(t, data, "nothing was sent")
	for _, c := range commands {
		assert.NotRegexp(t, `(?i)^(MAIL|RCPT|DATA)`, c)
	}
}

// A subject carries text a user chose (an inviter's name). A line break in
// it must not start a header of its own.
func TestSMTPSubjectCannotInjectHeaders(t *testing.T) {
	f := newFakeSMTP(t)
	require.NoError(t, f.sender(t, false).Send(ctx(t), "user@example.com",
		"Mallory\r\nContent-Type: text/html\r\nX-Injected: yes invited you", "body"))

	_, data := f.received()
	headers := strings.SplitN(data, "\r\n\r\n", 2)[0]
	assert.NotContains(t, headers, "\r\nX-Injected:")
	assert.NotContains(t, headers, "\r\nContent-Type: text/html")
}

func TestSMTPRefusesAnAddressWithALineBreak(t *testing.T) {
	f := newFakeSMTP(t)
	err := f.sender(t, false).Send(ctx(t), "user@example.com\r\nBcc: victim@example.com", "Hi", "body")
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

	err = NewSMTPSender(host, port, "", "", "noreply@example.com").Send(ctx(t), "user@example.com", "Hi", "body")
	require.ErrorContains(t, err, "email: dial")
}

// A server that stops answering costs the caller's deadline, not forever.
func TestSMTPHonoursTheContextDeadline(t *testing.T) {
	host, port := silentSMTP(t)
	c, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	err := NewSMTPSender(host, port, "", "", "noreply@example.com").Send(c, "user@example.com", "Hi", "body")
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
		result <- NewSMTPSender(host, port, "", "", "noreply@example.com").Send(c, "user@example.com", "Hi", "body")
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

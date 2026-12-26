package email

import (
	"context"
	"crypto/tls"
	"errors"
	"log/slog"
	"mime"
	"net"
	"net/smtp"
	"strings"
)

// ErrHeaderInjection means an address carried a line break. Addresses go
// into the message's headers, where a CR or LF would end one header and
// start another of the sender's choosing.
var ErrHeaderInjection = errors.New("email: line break in an address")

// ErrNoTLS means the server did not offer STARTTLS, and the
// sender's config doesn't set SMTPAllowPlaintext.
var ErrNoTLS = errors.New("email: server does not offer STARTTLS")

// stageError is a send that failed, and how far it had got. It is kept apart
// from err so that a log can say it without the server's words.
type stageError struct {
	stage string
	err   error
}

func (e *stageError) Error() string { return "email: " + e.stage + ": " + e.err.Error() }
func (e *stageError) Unwrap() error { return e.err }

type SMTPSender struct {
	host, port, user, pass, from string
	// allowPlaintext sends without STARTTLS when the server doesn't
	// advertise it. Anyone on the path can strip the advertisement and read
	// what follows, which for this package is activation and password-reset
	// links.
	allowPlaintext bool
	// tlsConfig is for tests, which talk to a server with its own
	// certificate; nil means verify against the host name as usual.
	tlsConfig *tls.Config
	logger    *slog.Logger
}

// NewSMTPSender uses cfg's From and SMTP fields, and ignores its Backend. It
// logs to slog.Default(); New takes a logger.
func NewSMTPSender(cfg *Config) *SMTPSender {
	return &SMTPSender{
		host: cfg.SMTPHost, port: cfg.SMTPPort, user: cfg.SMTPUser, pass: cfg.SMTPPass,
		from: cfg.From, allowPlaintext: cfg.SMTPAllowPlaintext,
		logger: slog.Default(),
	}
}

// Send hands one plain-text message to the server. An error means the server
// didn't confirm that it took the message; once it has, Send returns nil
// however the connection then ends. The connection honours ctx: a server that
// stops answering costs the caller's deadline, not forever.
func (s *SMTPSender) Send(ctx context.Context, to, subject, body string) error {
	if strings.ContainsAny(to, "\r\n") || strings.ContainsAny(s.from, "\r\n") {
		return ErrHeaderInjection
	}
	msg := s.message(to, subject, body)

	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", net.JoinHostPort(s.host, s.port))
	if err != nil {
		return &stageError{stage: "dial", err: err}
	}
	// Tie the whole conversation to ctx, not only the dial.
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}

	c, err := smtp.NewClient(conn, s.host)
	if err != nil {
		_ = conn.Close()
		return &stageError{stage: "greeting", err: err}
	}
	defer func() { _ = c.Close() }()

	if ok, _ := c.Extension("STARTTLS"); ok {
		cfg := s.tlsConfig
		if cfg == nil {
			cfg = &tls.Config{ServerName: s.host}
		}
		if err := c.StartTLS(cfg); err != nil {
			return &stageError{stage: "starttls", err: err}
		}
	} else if !s.allowPlaintext {
		return ErrNoTLS
	}

	// Only authenticate when credentials are configured: no-auth relays
	// (MailHog in local dev) refuse AUTH, and net/smtp's PlainAuth itself
	// refuses to send credentials over an unencrypted, non-localhost
	// connection.
	if s.user != "" {
		if err := c.Auth(smtp.PlainAuth("", s.user, s.pass, s.host)); err != nil {
			return &stageError{stage: "auth", err: err}
		}
	}
	if err := c.Mail(s.from); err != nil {
		return &stageError{stage: "mail from", err: err}
	}
	if err := c.Rcpt(to); err != nil {
		return &stageError{stage: "rcpt to", err: err}
	}
	w, err := c.Data()
	if err != nil {
		return &stageError{stage: "data", err: err}
	}
	if _, err := w.Write(msg); err != nil {
		return &stageError{stage: "write", err: err}
	}
	if err := w.Close(); err != nil {
		return &stageError{stage: "send via smtp", err: err}
	}
	if err := c.Quit(); err != nil {
		// The server has the message: an error here would make a caller that
		// retries send it twice.
		s.logger.LogAttrs(ctx, slog.LevelInfo, "email sent, but the mail server did not end the session cleanly",
			failure(&stageError{stage: "quit", err: err})...)
	}
	return nil
}

// message builds the headers and body. The subject can carry text a user
// chose (an inviter's display name), so its line breaks are flattened and
// it is MIME-encoded rather than trusted to be a single printable line.
func (s *SMTPSender) message(to, subject, body string) []byte {
	subject = strings.NewReplacer("\r", " ", "\n", " ").Replace(subject)
	return []byte("From: " + s.from + "\r\n" +
		"To: " + to + "\r\n" +
		"Subject: " + mime.QEncoding.Encode("utf-8", subject) + "\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: text/plain; charset=utf-8\r\n" +
		"\r\n" + body + "\r\n")
}

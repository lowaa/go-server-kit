// Package email wraps outbound email sending behind a small
// application-specific interface rather than calling imported/stdlib library
// code inline.
package email

import "context"

type Sender interface {
	Send(ctx context.Context, to, subject, body string) error
}

// Config configures New and NewSMTPSender. It is deliberately independent
// of any caller's own config type -- callers map their own config into this
// shape at the call site, so this package stays free of any one service's
// config dependency.
type Config struct {
	// Backend selects New's Sender implementation: "smtp" or "log". Any
	// other value, empty included, is ErrUnknownBackend.
	Backend string

	From string

	SMTPHost string
	SMTPPort string
	SMTPUser string
	SMTPPass string
	// SMTPAllowPlaintext sends even when the server offers no STARTTLS, for
	// a local relay (MailHog) only. Otherwise such a send is ErrNoTLS, so a
	// deployment that forgets the setting never sends a link in the clear.
	SMTPAllowPlaintext bool
}

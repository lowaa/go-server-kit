package authntest

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/lowaa/go-server-kit/auth/auth"
)

// defaultAccessTTL is the access token lifetime NewCredentials mints with
// when the config names none.
const defaultAccessTTL = 15 * time.Minute

// Credentials are the session tokens CheckAuthentication and CheckCSRF
// present: one the app must accept, and ones it must refuse.
type Credentials struct {
	// Valid is an access token for a user the app knows, carrying a
	// session id so the session's writes can be CSRF-checked.
	Valid string
	// CSRFToken is Valid's session's CSRF token.
	CSRFToken string
	// OtherSessionCSRFToken is a real CSRF token, but another session's.
	OtherSessionCSRFToken string
	// Refused are tokens a protected route must answer 401. An app may
	// add its own, a revoked session's say.
	Refused []*RefusedToken
}

// RefusedToken is a token a protected route must refuse, and why.
type RefusedToken struct {
	// Guarantee says what the token is, e.g. "an expired token".
	Guarantee string
	Token     string
	// CSRFToken is sent with Token; empty means Credentials.CSRFToken. A
	// token for another session needs that session's own, or a cookie
	// write is refused (403) for the mismatch before the session is
	// looked at.
	CSRFToken string
}

// CredentialsConfig says how to mint Credentials the app will verify.
type CredentialsConfig struct {
	// Secret is the app's JWT signing secret (auth.NewSigner's), at least
	// auth.MinDerivedKeySecret bytes.
	Secret []byte
	// CSRFSecret keys the app's auth.CSRFTokens; nil means Secret.
	CSRFSecret []byte
	// UserID and TenantID name a user the app's verifier accepts.
	UserID, TenantID uuid.UUID
	// SessionID is the session every minted token names; empty means a
	// fresh one. An app that looks sessions up needs a live session's id
	// here: it would refuse every token under an id it doesn't know,
	// whatever else was wrong with the token.
	SessionID string
	// AccessTTL is the app's access token lifetime; zero means 15 minutes.
	AccessTTL time.Duration
	// Now is the app's clock; nil means time.Now.
	Now func() time.Time
}

// NewCredentials mints, with auth.Signer, a valid session for cfg's user
// and the tokens a protected route must refuse: one expired, one whose
// signature is tampered with, one whose claims are tampered with under the
// original signature, an unsigned ("alg": "none") one, and two for
// another audience -- the kit's tokens carry no aud claim, so those are a
// refresh token presented as an access token, and a token signed with
// another secret, as another app or environment would issue.
func NewCredentials(cfg *CredentialsConfig) (*Credentials, error) {
	if len(cfg.Secret) < auth.MinDerivedKeySecret {
		return nil, fmt.Errorf("authntest: the signing secret must be at least %d bytes, got %d", auth.MinDerivedKeySecret, len(cfg.Secret))
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	ttl := cfg.AccessTTL
	if ttl == 0 {
		ttl = defaultAccessTTL
	}
	csrfSecret := cfg.CSRFSecret
	if csrfSecret == nil {
		csrfSecret = cfg.Secret
	}
	csrf, err := auth.NewCSRFTokens(csrfSecret)
	if err != nil {
		return nil, fmt.Errorf("authntest: csrf tokens: %w", err)
	}
	sessionID := cfg.SessionID
	if sessionID == "" {
		if sessionID, err = auth.NewSessionID(); err != nil {
			return nil, err
		}
	}
	otherSessionID, err := auth.NewSessionID()
	if err != nil {
		return nil, err
	}
	otherSecret := make([]byte, 32)
	if _, err := rand.Read(otherSecret); err != nil {
		return nil, fmt.Errorf("authntest: another secret: %w", err)
	}
	sess := &auth.Session{AuthTime: now(), ID: sessionID}
	signer := auth.NewSigner(cfg.Secret, ttl, ttl).WithClock(now)
	expiredSigner := auth.NewSigner(cfg.Secret, ttl, ttl).WithClock(func() time.Time { return now().Add(-ttl - time.Minute) })
	foreignSigner := auth.NewSigner(otherSecret, ttl, ttl).WithClock(now)

	m := &minter{user: cfg.UserID, tenant: cfg.TenantID, sess: sess}
	valid := m.access(signer)
	creds := &Credentials{
		Valid:                 valid,
		CSRFToken:             csrf.Token(sessionID),
		OtherSessionCSRFToken: csrf.Token(otherSessionID),
		Refused: []*RefusedToken{
			{Guarantee: "an expired token", Token: m.access(expiredSigner)},
			{Guarantee: "a tampered signature", Token: tamperSignature(valid)},
			{Guarantee: "tampered claims", Token: m.tamperClaims(valid)},
			{Guarantee: "an unsigned token", Token: m.unsigned(valid)},
			{Guarantee: "a refresh token", Token: m.refresh(signer)},
			{Guarantee: "another secret's token", Token: m.access(foreignSigner)},
		},
	}
	if m.err != nil {
		return nil, m.err
	}
	return creds, nil
}

// minter mints and alters tokens, keeping the first error so
// NewCredentials can build its list in one expression.
type minter struct {
	user, tenant uuid.UUID
	sess         *auth.Session
	err          error
}

func (m *minter) access(s *auth.Signer) string {
	tok, err := s.IssueSessionAccessToken(m.user, m.tenant, m.sess)
	m.keep(err)
	return tok
}

func (m *minter) refresh(s *auth.Signer) string {
	tok, err := s.IssueSessionRefreshToken(m.user, m.tenant, m.sess)
	m.keep(err)
	return tok
}

func (m *minter) keep(err error) {
	if m.err == nil && err != nil {
		m.err = fmt.Errorf("authntest: mint token: %w", err)
	}
}

// base64URLAlphabet is the JWT segments' alphabet, in order.
const base64URLAlphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"

// tamperSignature moves the signature's first character to the next one
// in the alphabet. A first character's six bits all land in the first
// decoded byte, so this always changes the signature (a last character can
// differ only in padding bits that decode to the same bytes). Branch-free,
// because the signature is random: a branch on its value would run only
// sometimes.
func tamperSignature(token string) string {
	i := strings.LastIndexByte(token, '.') + 1
	next := base64URLAlphabet[(strings.IndexByte(base64URLAlphabet, token[i])+1)%len(base64URLAlphabet)]
	return token[:i] + string(next) + token[i+1:]
}

// tamperClaims moves the token into another tenant, keeping the original
// signature: what an attacker who can read their own token would try.
func (m *minter) tamperClaims(token string) string {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		m.keep(errors.New("not a JWT"))
		return ""
	}
	claims, err := decodeSegment(parts[1])
	if err != nil {
		m.keep(err)
		return ""
	}
	claims["tenant_id"] = uuid.New().String()
	parts[1] = m.encodeSegment(claims)
	return strings.Join(parts, ".")
}

// unsigned is token's claims under "alg": "none" with no signature: the
// algorithm-confusion attack a verifier that trusts the header falls for.
func (m *minter) unsigned(token string) string {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		m.keep(errors.New("not a JWT"))
		return ""
	}
	return m.encodeSegment(map[string]any{"alg": "none", "typ": "JWT"}) + "." + parts[1] + "."
}

func decodeSegment(seg string) (map[string]any, error) {
	raw, err := base64.RawURLEncoding.DecodeString(seg)
	if err != nil {
		return nil, fmt.Errorf("decode JWT segment: %w", err)
	}
	out := map[string]any{}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("decode JWT segment: %w", err)
	}
	return out, nil
}

func (m *minter) encodeSegment(v map[string]any) string {
	raw, err := json.Marshal(v)
	m.keep(err)
	return base64.RawURLEncoding.EncodeToString(raw)
}

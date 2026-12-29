package oauth

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"slices"
)

// Errors that [Client.Complete] wraps when starting again may help the user. Any
// other error is a failure of the provider or of the configuration.
var (
	// ErrUnknownProvider means that no provider has the given name.
	ErrUnknownProvider = errors.New("oauth: unknown provider")
	// ErrInvalidState means that the callback does not belong to the secret: the
	// browser did not start this sign-in, or started another one since.
	ErrInvalidState = errors.New("oauth: the callback does not belong to this sign-in")
	// ErrDenied means that the user declined at the provider.
	ErrDenied = errors.New("oauth: the user declined")
	// ErrRejected means that the authorization code is missing, expired or used.
	ErrRejected = errors.New("oauth: the authorization code was not accepted")
)

// Identity is the user as the provider describes them. Provider and Subject
// together identify the account for good; the other fields are for display, may
// be empty, and may belong to somebody else tomorrow.
type Identity struct {
	Provider string
	Subject  string
	Username string
	Name     string
	Email    string
	// EmailVerified reports that the provider vouches for Email.
	EmailVerified bool
	AvatarURL     string
}

// Request is one sign-in, as a [Provider] needs it. AuthorizeURL and Identify get
// the same values.
type Request struct {
	RedirectURI string
	State       string
	// Verifier is the PKCE code verifier. Only its S256 challenge may be in the
	// authorize URL.
	Verifier string
	// Nonce ties an OpenID Connect ID token to this sign-in.
	Nonce string
}

// Provider is an identity provider. Implementations must be safe for concurrent
// use.
type Provider interface {
	// Name is the provider's name in the redirect URI and in Identity.Provider,
	// which makes it part of the stored account key. It must not change.
	Name() string
	// AuthorizeURL returns the page where the user approves the sign-in.
	AuthorizeURL(req Request) string
	// Identify trades the code for the identity of the user. It returns an error
	// wrapping ErrRejected when the provider does not accept the code. The
	// client fills in Identity.Provider.
	Identify(ctx context.Context, req Request, code string) (Identity, error)
}

// Client runs sign-ins with a fixed set of providers.
type Client struct {
	redirectURL *url.URL
	providers   map[string]Provider
	names       []string
}

// New returns a client for the given providers. The redirect URI of a provider is
// redirectURL followed by "/" and its name. New fails when redirectURL is not an
// absolute http(s) URL or has a query or a fragment, and when a provider's name is
// empty or used twice.
func New(redirectURL string, providers ...Provider) (*Client, error) {
	u, err := url.Parse(redirectURL)
	if err != nil {
		return nil, fmt.Errorf("oauth: redirect URL: %w", err)
	}
	if (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("oauth: redirect URL %q is not an absolute http(s) URL without query and fragment", redirectURL)
	}
	c := &Client{redirectURL: u, providers: make(map[string]Provider, len(providers))}
	for _, p := range providers {
		name := p.Name()
		if name == "" {
			return nil, errors.New("oauth: a provider has no name")
		}
		if _, ok := c.providers[name]; ok {
			return nil, fmt.Errorf("oauth: two providers are named %q", name)
		}
		c.providers[name] = p
		c.names = append(c.names, name)
	}
	return c, nil
}

// Names returns the names of the providers in the order given to [New], for a
// login page that lists them.
func (c *Client) Names() []string {
	return slices.Clone(c.names)
}

// Attempt is a sign-in that has begun.
type Attempt struct {
	// URL is the provider's page to send the browser to.
	URL string
	// Secret has to come back to [Client.Complete] from the same browser. It is
	// not in URL, and must not get into any other.
	Secret string
}

// Begin starts a sign-in. Its only error is [ErrUnknownProvider].
func (c *Client) Begin(provider string) (Attempt, error) {
	p, ok := c.providers[provider]
	if !ok {
		return Attempt{}, ErrUnknownProvider
	}
	raw := make([]byte, 32)
	_, _ = rand.Read(raw) // never fails
	secret := base64.RawURLEncoding.EncodeToString(raw)
	return Attempt{URL: p.AuthorizeURL(c.request(provider, secret)), Secret: secret}, nil
}

// Callback holds the query parameters of the provider's redirect.
type Callback struct {
	Code  string // code
	State string // state
	Error string // error, set instead of code when the sign-in failed
}

// Complete finishes the sign-in that [Client.Begin] started with the same provider
// and returned secret for. It asks the provider who the user is, so it takes as
// long as the provider does.
func (c *Client) Complete(ctx context.Context, provider, secret string, cb Callback) (Identity, error) {
	p, ok := c.providers[provider]
	if !ok {
		return Identity{}, ErrUnknownProvider
	}
	req := c.request(provider, secret)
	// An empty secret has a state too, which anybody can compute.
	if secret == "" || !hmac.Equal([]byte(cb.State), []byte(req.State)) {
		return Identity{}, ErrInvalidState
	}
	switch {
	case cb.Error == "access_denied":
		return Identity{}, ErrDenied
	case cb.Error != "":
		return Identity{}, fmt.Errorf("oauth: %s answered %q", provider, cb.Error)
	case cb.Code == "":
		return Identity{}, ErrRejected
	}
	id, err := p.Identify(ctx, req, cb.Code)
	if err != nil {
		return Identity{}, fmt.Errorf("oauth: %s: %w", provider, err)
	}
	if id.Subject == "" {
		return Identity{}, fmt.Errorf("oauth: %s returned no subject", provider)
	}
	id.Provider = provider
	return id, nil
}

// request derives the parameters of a sign-in from its secret, so that nothing has
// to be stored. The provider's name goes in as well: the state of one provider is
// not valid for another.
func (c *Client) request(provider, secret string) Request {
	derive := func(use string) string {
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write([]byte(use + ":" + provider))
		return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	}
	return Request{
		RedirectURI: c.redirectURL.JoinPath(provider).String(),
		State:       derive("state"),
		Verifier:    derive("verifier"),
		Nonce:       derive("nonce"),
	}
}

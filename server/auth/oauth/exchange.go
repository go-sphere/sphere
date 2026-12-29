package oauth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"golang.org/x/oauth2"
)

// Option configures [NewGitHub] and [NewOIDC].
type Option func(*options)

type options struct {
	client *http.Client
}

// WithHTTPClient sets the client for requests to the provider, for a proxy,
// retries, or a fake provider in tests. The default gives up after 10 seconds and
// follows no redirects.
func WithHTTPClient(client *http.Client) Option {
	return func(o *options) { o.client = client }
}

func newOptions(opts []Option) options {
	o := options{client: &http.Client{
		Timeout: 10 * time.Second,
		// The requests carry the client secret and the access token.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
	for _, opt := range opts {
		opt(&o)
	}
	return o
}

func authorizeURL(conf *oauth2.Config, req Request, opts ...oauth2.AuthCodeOption) string {
	opts = append(opts, redirectURI(req), oauth2.S256ChallengeOption(req.Verifier))
	return conf.AuthCodeURL(req.State, opts...)
}

// redirectURI sets the redirect URI for one request. Setting it on a copy of the
// config would lose what conf has learned about how the provider wants the client
// secret.
func redirectURI(req Request) oauth2.AuthCodeOption {
	return oauth2.SetAuthURLParam("redirect_uri", req.RedirectURI)
}

func exchange(ctx context.Context, conf *oauth2.Config, client *http.Client, req Request, code string) (*oauth2.Token, error) {
	ctx = context.WithValue(ctx, oauth2.HTTPClient, client)
	token, err := conf.Exchange(ctx, code, redirectURI(req), oauth2.VerifierOption(req.Verifier))
	if err == nil {
		return token, nil
	}
	if retrieveErr, ok := errors.AsType[*oauth2.RetrieveError](err); ok {
		switch retrieveErr.ErrorCode {
		case "invalid_grant", "bad_verification_code": // the latter is GitHub's
			return nil, fmt.Errorf("%w: %s", ErrRejected, retrieveErr.ErrorCode)
		case "": // the error text would hold the whole body, often a web page
			return nil, fmt.Errorf("exchange code: the token endpoint answered %s", retrieveErr.Response.Status)
		}
	}
	return nil, fmt.Errorf("exchange code: %w", err)
}

package oauth

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

// OIDC signs in with an OpenID Connect provider. Create it with [NewOIDC].
type OIDC struct {
	name     string
	conf     *oauth2.Config
	verifier *oidc.IDTokenVerifier
	client   *http.Client
}

// NewOIDC returns a provider for the OpenID Connect issuer, such as
// https://accounts.google.com. It reads the issuer's discovery document, so it
// needs the network and fails when the issuer is unreachable or wrong. name is the
// application's own name for it; see [Provider] on why it must not change.
//
// It asks for the scopes openid, profile and email. The identity comes from the ID
// token, whose signature, issuer, audience, expiry and nonce are checked.
func NewOIDC(ctx context.Context, name, issuer, clientID, clientSecret string, opts ...Option) (*OIDC, error) {
	client := newOptions(opts).client
	provider, err := oidc.NewProvider(oidc.ClientContext(ctx, client), issuer)
	if err != nil {
		return nil, fmt.Errorf("oauth: discover %s: %w", name, err)
	}
	return &OIDC{
		name: name,
		conf: &oauth2.Config{
			ClientID:     clientID,
			ClientSecret: clientSecret,
			Endpoint:     provider.Endpoint(),
			Scopes:       []string{oidc.ScopeOpenID, "profile", "email"},
		},
		verifier: provider.Verifier(&oidc.Config{ClientID: clientID}),
		client:   client,
	}, nil
}

// Name returns the name given to [NewOIDC].
func (o *OIDC) Name() string { return o.name }

// AuthorizeURL implements [Provider].
func (o *OIDC) AuthorizeURL(req Request) string {
	return authorizeURL(o.conf, req, oidc.Nonce(req.Nonce))
}

// Identify implements [Provider].
func (o *OIDC) Identify(ctx context.Context, req Request, code string) (Identity, error) {
	token, err := exchange(ctx, o.conf, o.client, req, code)
	if err != nil {
		return Identity{}, err
	}
	raw, ok := token.Extra("id_token").(string)
	if !ok {
		return Identity{}, errors.New("the token response has no ID token")
	}
	idToken, err := o.verifier.Verify(oidc.ClientContext(ctx, o.client), raw)
	if err != nil {
		return Identity{}, fmt.Errorf("verify ID token: %w", err)
	}
	if idToken.Nonce != req.Nonce {
		return Identity{}, errors.New("verify ID token: it was issued for another sign-in")
	}
	var claims struct {
		Username      string `json:"preferred_username"`
		Name          string `json:"name"`
		Email         string `json:"email"`
		EmailVerified bool   `json:"email_verified"`
		Picture       string `json:"picture"`
	}
	if err := idToken.Claims(&claims); err != nil {
		return Identity{}, fmt.Errorf("read ID token: %w", err)
	}
	return Identity{
		Subject:       idToken.Subject,
		Username:      claims.Username,
		Name:          claims.Name,
		Email:         claims.Email,
		EmailVerified: claims.EmailVerified,
		AvatarURL:     claims.Picture,
	}, nil
}

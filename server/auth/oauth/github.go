package oauth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"

	"golang.org/x/oauth2"
)

const maxGitHubUserBytes = 1 << 20

// GitHub signs in with a GitHub account. Create it with [NewGitHub].
type GitHub struct {
	conf   *oauth2.Config
	client *http.Client
}

// NewGitHub returns the provider "github" for an OAuth app. It asks for no scope,
// so it reads the public profile only: Identity.Email is empty unless the user
// shows an address there, and EmailVerified is always false. Identity.Subject is
// the numeric account ID, which stays when the user renames the account.
func NewGitHub(clientID, clientSecret string, opts ...Option) *GitHub {
	return &GitHub{
		conf: &oauth2.Config{
			ClientID:     clientID,
			ClientSecret: clientSecret,
			Endpoint: oauth2.Endpoint{
				AuthURL:   "https://github.com/login/oauth/authorize",
				TokenURL:  "https://github.com/login/oauth/access_token",
				AuthStyle: oauth2.AuthStyleInParams,
			},
		},
		client: newOptions(opts).client,
	}
}

// Name returns "github".
func (g *GitHub) Name() string { return "github" }

// AuthorizeURL implements [Provider].
func (g *GitHub) AuthorizeURL(req Request) string {
	return authorizeURL(g.conf, req)
}

// Identify implements [Provider].
func (g *GitHub) Identify(ctx context.Context, req Request, code string) (Identity, error) {
	token, err := exchange(ctx, g.conf, g.client, req, code)
	if err != nil {
		return Identity{}, err
	}
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.github.com/user", nil)
	if err != nil {
		return Identity{}, err
	}
	token.SetAuthHeader(r)
	r.Header.Set("Accept", "application/vnd.github+json")
	resp, err := g.client.Do(r)
	if err != nil {
		return Identity{}, fmt.Errorf("read user: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return Identity{}, fmt.Errorf("read user: HTTP %d", resp.StatusCode)
	}
	var user struct {
		ID        int64  `json:"id"`
		Login     string `json:"login"`
		Name      string `json:"name"`
		Email     string `json:"email"`
		AvatarURL string `json:"avatar_url"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxGitHubUserBytes)).Decode(&user); err != nil {
		return Identity{}, fmt.Errorf("read user: %w", err)
	}
	if user.ID <= 0 {
		return Identity{}, errors.New("read user: no account ID")
	}
	return Identity{
		Subject:   strconv.FormatInt(user.ID, 10),
		Username:  user.Login,
		Name:      user.Name,
		Email:     user.Email,
		AvatarURL: user.AvatarURL,
	}, nil
}

package oauth_test

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-sphere/sphere/server/auth/oauth"
	"github.com/golang-jwt/jwt/v5"
)

const (
	redirectURL  = "https://app.example.com/oauth/callback"
	clientID     = "client-id"
	clientSecret = "client-secret"
)

// fakeProvider plays GitHub and an OpenID Connect issuer. Like a real one it
// checks the client, the redirect URI and the PKCE challenge, and takes each code
// once.
type fakeProvider struct {
	t      *testing.T
	server *httptest.Server
	key    *rsa.PrivateKey

	// formSecretOnly refuses the client secret in the Authorization header.
	formSecretOnly bool
	// tokenError, when set, answers every token request.
	tokenError string
	// editClaims changes the ID token before it is signed.
	editClaims func(map[string]any)

	mu            sync.Mutex
	codes         map[string]url.Values // authorize parameters by code
	tokenRequests int
}

func newFakeProvider(t *testing.T) *fakeProvider {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	p := &fakeProvider{
		t:     t,
		key:   key,
		codes: make(map[string]url.Values),
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		p.reply(w, http.StatusOK, map[string]string{
			"issuer":                 p.server.URL,
			"authorization_endpoint": p.server.URL + "/authorize",
			"token_endpoint":         p.server.URL + "/token",
			"jwks_uri":               p.server.URL + "/keys",
		})
	})
	mux.HandleFunc("GET /keys", func(w http.ResponseWriter, _ *http.Request) {
		p.reply(w, http.StatusOK, map[string]any{"keys": []map[string]string{{
			"kty": "RSA", "alg": "RS256", "use": "sig", "kid": "k1",
			"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
			"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes()),
		}}})
	})
	mux.HandleFunc("POST /token", p.token)
	mux.HandleFunc("POST /login/oauth/access_token", p.token)
	mux.HandleFunc("GET /user", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer access-token" {
			p.reply(w, http.StatusUnauthorized, map[string]string{"message": "Bad credentials"})
			return
		}
		p.reply(w, http.StatusOK, map[string]any{"id": 42, "login": "octocat", "name": "Octo", "avatar_url": "https://a.example/42"})
	})
	p.server = httptest.NewServer(mux)
	t.Cleanup(p.server.Close)
	return p
}

func (p *fakeProvider) reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		p.t.Errorf("write response: %v", err)
	}
}

func (p *fakeProvider) token(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.tokenRequests++

	github := r.URL.Path == "/login/oauth/access_token"
	fail := func(standard, githubCode string) {
		if github { // GitHub reports errors with a 200
			p.reply(w, http.StatusOK, map[string]string{"error": githubCode})
			return
		}
		p.reply(w, http.StatusBadRequest, map[string]string{"error": standard})
	}
	if p.tokenError != "" {
		fail(p.tokenError, p.tokenError)
		return
	}
	id, secret, basic := r.BasicAuth()
	if !basic {
		id, secret = r.FormValue("client_id"), r.FormValue("client_secret")
	}
	if id != clientID || secret != clientSecret || (basic && p.formSecretOnly) {
		fail("invalid_client", "incorrect_client_credentials")
		return
	}
	asked, ok := p.codes[r.FormValue("code")]
	delete(p.codes, r.FormValue("code"))
	challenge := sha256.Sum256([]byte(r.FormValue("code_verifier")))
	if !ok || asked.Get("redirect_uri") != r.FormValue("redirect_uri") ||
		asked.Get("code_challenge_method") != "S256" ||
		asked.Get("code_challenge") != base64.RawURLEncoding.EncodeToString(challenge[:]) {
		fail("invalid_grant", "bad_verification_code")
		return
	}
	reply := map[string]string{"access_token": "access-token", "token_type": "bearer"}
	if !github {
		claims := map[string]any{
			"iss": p.server.URL, "aud": clientID, "sub": "user-1", "nonce": asked.Get("nonce"),
			"iat": time.Now().Unix(), "exp": time.Now().Add(time.Minute).Unix(),
			"preferred_username": "alice", "name": "Alice", "email": "alice@example.com", "email_verified": true,
		}
		if p.editClaims != nil {
			p.editClaims(claims)
		}
		idToken := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims(claims))
		idToken.Header["kid"] = "k1"
		signed, err := idToken.SignedString(p.key)
		if err != nil {
			p.t.Errorf("sign ID token: %v", err)
		}
		reply["id_token"] = signed
	}
	p.reply(w, http.StatusOK, reply)
}

// approve is the user agreeing on the page at authorizeURL: it returns what the
// redirect back to the application carries.
func (p *fakeProvider) approve(authorizeURL string) oauth.Callback {
	p.t.Helper()
	query := queryOf(p.t, authorizeURL)
	code := rand.Text()
	p.mu.Lock()
	defer p.mu.Unlock()
	p.codes[code] = query
	return oauth.Callback{Code: code, State: query.Get("state")}
}

// RoundTrip sends requests for GitHub to the fake.
func (p *fakeProvider) RoundTrip(r *http.Request) (*http.Response, error) {
	if strings.HasSuffix(r.URL.Host, "github.com") {
		r = r.Clone(r.Context())
		r.URL.Scheme, r.URL.Host = "http", p.server.Listener.Addr().String()
	}
	return http.DefaultTransport.RoundTrip(r)
}

func (p *fakeProvider) client(redirectURL string) *oauth.Client {
	p.t.Helper()
	viaFake := oauth.WithHTTPClient(&http.Client{Transport: p})
	corp, err := oauth.NewOIDC(p.t.Context(), "corp", p.server.URL, clientID, clientSecret, viaFake)
	if err != nil {
		p.t.Fatalf("NewOIDC: %v", err)
	}
	client, err := oauth.New(redirectURL, oauth.NewGitHub(clientID, clientSecret, viaFake), corp)
	if err != nil {
		p.t.Fatalf("New: %v", err)
	}
	return client
}

func queryOf(t *testing.T, rawURL string) url.Values {
	t.Helper()
	u, err := url.Parse(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	return u.Query()
}

func begin(t *testing.T, client *oauth.Client, provider string) oauth.Attempt {
	t.Helper()
	attempt, err := client.Begin(provider)
	if err != nil {
		t.Fatalf("Begin(%q): %v", provider, err)
	}
	return attempt
}

// eachProvider runs test against GitHub and against OpenID Connect.
func eachProvider(t *testing.T, test func(t *testing.T, fake *fakeProvider, client *oauth.Client, provider string)) {
	for _, provider := range []string{"github", "corp"} {
		t.Run(provider, func(t *testing.T) {
			fake := newFakeProvider(t)
			test(t, fake, fake.client(redirectURL), provider)
		})
	}
}

func TestSignIn(t *testing.T) {
	want := map[string]oauth.Identity{
		"github": {Provider: "github", Subject: "42", Username: "octocat", Name: "Octo", AvatarURL: "https://a.example/42"},
		"corp": {
			Provider: "corp", Subject: "user-1", Username: "alice", Name: "Alice",
			Email: "alice@example.com", EmailVerified: true,
		},
	}
	eachProvider(t, func(t *testing.T, fake *fakeProvider, client *oauth.Client, provider string) {
		attempt := begin(t, client, provider)
		if got := queryOf(t, attempt.URL).Get("redirect_uri"); got != redirectURL+"/"+provider {
			t.Errorf("redirect_uri = %q", got)
		}
		if strings.Contains(attempt.URL, attempt.Secret) {
			t.Error("the authorize URL contains the secret")
		}
		// Another replica finishes: it shares the configuration and nothing else.
		got, err := fake.client(redirectURL).Complete(t.Context(), provider, attempt.Secret, fake.approve(attempt.URL))
		if err != nil {
			t.Fatalf("Complete: %v", err)
		}
		if got != want[provider] {
			t.Errorf("identity = %+v, want %+v", got, want[provider])
		}
	})
}

func TestAttacksFail(t *testing.T) {
	eachProvider(t, func(t *testing.T, fake *fakeProvider, client *oauth.Client, provider string) {
		victim, attacker := begin(t, client, provider), begin(t, client, provider)
		complete := func(secret string, cb oauth.Callback) error {
			_, err := client.Complete(t.Context(), provider, secret, cb)
			return err
		}

		// Login CSRF: the victim opens a callback link of the attacker, and would
		// end up in the attacker's account.
		link := fake.approve(attacker.URL)
		if err := complete(victim.Secret, link); !errors.Is(err, oauth.ErrInvalidState) {
			t.Errorf("foreign callback: err = %v, want ErrInvalidState", err)
		}
		if err := complete("", link); !errors.Is(err, oauth.ErrInvalidState) {
			t.Errorf("foreign callback without a sign-in: err = %v, want ErrInvalidState", err)
		}

		// Code injection: the attacker got hold of the victim's code and presents
		// it as the answer to their own sign-in.
		stolen := oauth.Callback{Code: fake.approve(victim.URL).Code, State: queryOf(t, attacker.URL).Get("state")}
		if err := complete(attacker.Secret, stolen); !errors.Is(err, oauth.ErrRejected) {
			t.Errorf("stolen code: err = %v, want ErrRejected", err)
		}

		// Replay of a finished sign-in.
		cb := fake.approve(victim.URL)
		if err := complete(victim.Secret, cb); err != nil {
			t.Fatalf("Complete: %v", err)
		}
		if err := complete(victim.Secret, cb); !errors.Is(err, oauth.ErrRejected) {
			t.Errorf("replay: err = %v, want ErrRejected", err)
		}
	})
}

// TestEmptySecretIsRefused covers a client that sends no secret together with the
// state that belongs to an empty one, which anybody can compute.
func TestEmptySecretIsRefused(t *testing.T) {
	mac := hmac.New(sha256.New, nil)
	mac.Write([]byte("state:github"))
	cb := oauth.Callback{Code: "code", State: base64.RawURLEncoding.EncodeToString(mac.Sum(nil))}
	client := newFakeProvider(t).client(redirectURL)
	if _, err := client.Complete(t.Context(), "github", "", cb); !errors.Is(err, oauth.ErrInvalidState) {
		t.Errorf("err = %v, want ErrInvalidState", err)
	}
}

// TestProvidersCannotBeMixed covers the mix-up attack: what one provider was asked
// must not be finished with another.
func TestProvidersCannotBeMixed(t *testing.T) {
	fake := newFakeProvider(t)
	client := fake.client(redirectURL)
	attempt := begin(t, client, "github")
	_, err := client.Complete(t.Context(), "corp", attempt.Secret, fake.approve(attempt.URL))
	if !errors.Is(err, oauth.ErrInvalidState) {
		t.Errorf("err = %v, want ErrInvalidState", err)
	}
}

func TestIDTokenIsChecked(t *testing.T) {
	for name, edit := range map[string]func(map[string]any){
		"nonce of another sign-in": func(c map[string]any) { c["nonce"] = "other" },
		"no nonce":                 func(c map[string]any) { delete(c, "nonce") },
		"another audience":         func(c map[string]any) { c["aud"] = "other-client" },
		"another issuer":           func(c map[string]any) { c["iss"] = "https://evil.example" },
		"expired":                  func(c map[string]any) { c["exp"] = time.Now().Add(-time.Hour).Unix() },
		"no subject":               func(c map[string]any) { delete(c, "sub") },
	} {
		t.Run(name, func(t *testing.T) {
			fake := newFakeProvider(t)
			fake.editClaims = edit
			client := fake.client(redirectURL)
			attempt := begin(t, client, "corp")
			if id, err := client.Complete(t.Context(), "corp", attempt.Secret, fake.approve(attempt.URL)); err == nil {
				t.Errorf("accepted as %+v", id)
			}
		})
	}
}

func TestIDTokenSignedByAnotherKeyIsRefused(t *testing.T) {
	fake := newFakeProvider(t)
	client := fake.client(redirectURL)
	other, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	fake.key = other // the issuer still publishes the first one
	attempt := begin(t, client, "corp")
	if id, err := client.Complete(t.Context(), "corp", attempt.Secret, fake.approve(attempt.URL)); err == nil {
		t.Errorf("accepted as %+v", id)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// TestErrorLeavesOutErrorPage covers GitHub's answer to an unknown client ID, and
// proxies that are down: a whole web page, which must not end up in the log.
func TestErrorLeavesOutErrorPage(t *testing.T) {
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		rec.WriteHeader(http.StatusNotFound)
		_, _ = rec.WriteString("<html>page</html>")
		resp := rec.Result()
		resp.Request = r
		return resp, nil
	})
	client, err := oauth.New(redirectURL,
		oauth.NewGitHub(clientID, clientSecret, oauth.WithHTTPClient(&http.Client{Transport: transport})))
	if err != nil {
		t.Fatal(err)
	}
	attempt := begin(t, client, "github")
	cb := oauth.Callback{Code: "code", State: queryOf(t, attempt.URL).Get("state")}
	_, err = client.Complete(t.Context(), "github", attempt.Secret, cb)
	if err == nil || errors.Is(err, oauth.ErrRejected) {
		t.Fatalf("err = %v, want a provider failure", err)
	}
	if msg := err.Error(); !strings.Contains(msg, "404") || strings.Contains(msg, "<html>") {
		t.Errorf("err = %q, want the status without the page", msg)
	}
}

// TestFailuresAreToldApart pins what an application branches on: the user can
// start again, or somebody has to look at the provider or the configuration.
func TestFailuresAreToldApart(t *testing.T) {
	sentinels := []error{oauth.ErrUnknownProvider, oauth.ErrInvalidState, oauth.ErrDenied, oauth.ErrRejected}
	for name, tc := range map[string]struct {
		change func(*fakeProvider, *oauth.Callback)
		want   error // nil: none of the sentinels
	}{
		"declined":         {func(_ *fakeProvider, cb *oauth.Callback) { cb.Code, cb.Error = "", "access_denied" }, oauth.ErrDenied},
		"no code":          {func(_ *fakeProvider, cb *oauth.Callback) { cb.Code = "" }, oauth.ErrRejected},
		"made-up code":     {func(_ *fakeProvider, cb *oauth.Callback) { cb.Code = "made-up" }, oauth.ErrRejected},
		"provider error":   {func(_ *fakeProvider, cb *oauth.Callback) { cb.Code, cb.Error = "", "server_error" }, nil},
		"wrong app secret": {func(p *fakeProvider, _ *oauth.Callback) { p.tokenError = "invalid_client" }, nil},
		"provider down":    {func(p *fakeProvider, _ *oauth.Callback) { p.server.Close() }, nil},
	} {
		t.Run(name, func(t *testing.T) {
			eachProvider(t, func(t *testing.T, fake *fakeProvider, client *oauth.Client, provider string) {
				attempt := begin(t, client, provider)
				cb := fake.approve(attempt.URL)
				tc.change(fake, &cb)
				_, err := client.Complete(t.Context(), provider, attempt.Secret, cb)
				if err == nil {
					t.Fatal("err = nil")
				}
				for _, sentinel := range sentinels {
					if got, want := errors.Is(err, sentinel), sentinel == tc.want; got != want {
						t.Errorf("errors.Is(%q, %q) = %t, want %t", err, sentinel, got, want)
					}
				}
			})
		})
	}
}

// TestClientSecretStyleIsRemembered covers a provider that takes the client secret
// in the form only: finding out costs one extra request, once.
func TestClientSecretStyleIsRemembered(t *testing.T) {
	fake := newFakeProvider(t)
	fake.formSecretOnly = true
	client := fake.client(redirectURL)
	for i, want := range []int{2, 3} {
		attempt := begin(t, client, "corp")
		if _, err := client.Complete(t.Context(), "corp", attempt.Secret, fake.approve(attempt.URL)); err != nil {
			t.Fatalf("sign-in %d: %v", i+1, err)
		}
		if fake.tokenRequests != want {
			t.Errorf("token requests after sign-in %d = %d, want %d", i+1, fake.tokenRequests, want)
		}
	}
}

func TestUnknownProvider(t *testing.T) {
	client := newFakeProvider(t).client(redirectURL)
	if _, err := client.Begin("gitlab"); !errors.Is(err, oauth.ErrUnknownProvider) {
		t.Errorf("Begin: err = %v, want ErrUnknownProvider", err)
	}
	if _, err := client.Complete(t.Context(), "gitlab", "secret", oauth.Callback{}); !errors.Is(err, oauth.ErrUnknownProvider) {
		t.Errorf("Complete: err = %v, want ErrUnknownProvider", err)
	}
	if got, want := client.Names(), []string{"github", "corp"}; !slices.Equal(got, want) {
		t.Errorf("Names = %v, want %v", got, want)
	}
}

func TestNewRejectsMisconfiguration(t *testing.T) {
	github := oauth.NewGitHub(clientID, clientSecret)
	for name, tc := range map[string]struct {
		redirectURL string
		providers   []oauth.Provider
	}{
		"no URL":           {"", nil},
		"relative URL":     {"/oauth/callback", nil},
		"other scheme":     {"ftp://app.example.com/callback", nil},
		"query":            {redirectURL + "?a=b", nil},
		"fragment":         {redirectURL + "#/login", nil},
		"provider twice":   {redirectURL, []oauth.Provider{github, github}},
		"provider unnamed": {redirectURL, []oauth.Provider{&oauth.OIDC{}}},
	} {
		if _, err := oauth.New(tc.redirectURL, tc.providers...); err == nil {
			t.Errorf("%s: New succeeded", name)
		}
	}
	if _, err := oauth.New(redirectURL+"/", github); err != nil {
		t.Errorf("trailing slash: %v", err)
	}
}

func TestNewOIDCNeedsTheIssuer(t *testing.T) {
	fake := newFakeProvider(t)
	if _, err := oauth.NewOIDC(t.Context(), "corp", fake.server.URL+"/other", clientID, clientSecret); err == nil {
		t.Error("NewOIDC accepted a URL without a discovery document")
	}
}

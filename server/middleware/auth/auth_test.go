package auth

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"testing"

	"github.com/go-sphere/httpx"
	"github.com/go-sphere/httpx/httpxmock"
	"github.com/go-sphere/sphere/log"
	"github.com/go-sphere/sphere/server/auth/authorizer"
)

type stubClaims struct {
	uid        int64
	uidErr     error
	subject    string
	subjectErr error
	roles      []string
	rolesErr   error
}

func (c stubClaims) GetUID() (int64, error)      { return c.uid, c.uidErr }
func (c stubClaims) GetSubject() (string, error) { return c.subject, c.subjectErr }
func (c stubClaims) GetRoles() ([]string, error) { return c.roles, c.rolesErr }

func TestParserTokenClaimsErrors(t *testing.T) {
	t.Parallel()

	uidErr := errors.New("uid unavailable")

	tests := []struct {
		name        string
		claims      stubClaims
		wantErr     error
		wantData    bool
		wantUID     int64
		wantSubject string
		wantRoles   []string
	}{
		{
			name:    "uid error rejects the request",
			claims:  stubClaims{uidErr: uidErr, subject: "alice", roles: []string{"admin"}},
			wantErr: uidErr,
		},
		{
			// A claims implementation that returns (zero, nil) instead of
			// MissingUIDError must not authenticate: every token signed with
			// the same secret would otherwise share one identity.
			name:    "zero uid without error is rejected",
			claims:  stubClaims{uid: 0, subject: "alice", roles: []string{"admin"}},
			wantErr: authorizer.MissingUIDError,
		},
		{
			name:      "subject error leaves subject empty",
			claims:    stubClaims{uid: 7, subjectErr: errors.New("no subject"), roles: []string{"admin"}},
			wantData:  true,
			wantUID:   7,
			wantRoles: []string{"admin"},
		},
		{
			name:        "roles error leaves roles nil",
			claims:      stubClaims{uid: 7, subject: "alice", rolesErr: errors.New("no roles")},
			wantData:    true,
			wantUID:     7,
			wantSubject: "alice",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			ctx := httpxmock.New(nil)
			parser := authorizer.ParserFunc[int64, stubClaims](func(context.Context, string) (stubClaims, error) {
				return tt.claims, nil
			})

			err := parserToken[int64, stubClaims](ctx, "token", nil, parser)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("parserToken() error = %v, want %v", err, tt.wantErr)
			}

			data, ok := authorizer.GetAuthData[int64](ctx.Context())
			if ok != tt.wantData {
				t.Fatalf("auth data present = %v, want %v", ok, tt.wantData)
			}
			if !tt.wantData {
				return
			}
			if data.UID != tt.wantUID {
				t.Errorf("UID = %d, want %d", data.UID, tt.wantUID)
			}
			if data.Subject != tt.wantSubject {
				t.Errorf("Subject = %q, want %q", data.Subject, tt.wantSubject)
			}
			if !slices.Equal(data.Roles, tt.wantRoles) {
				t.Errorf("Roles = %v, want %v", data.Roles, tt.wantRoles)
			}
		})
	}
}

func TestUnauthorizedErrorPreservesUserMessage(t *testing.T) {
	t.Parallel()

	err := unauthorizedError(authorizer.TokenNotFoundError)
	code, status, message := httpx.ParseError(err)
	wantCode, wantStatus, wantMessage := httpx.ParseError(authorizer.TokenNotFoundError)

	if code != wantCode || status != wantStatus || message != wantMessage {
		t.Fatalf(
			"unauthorized error mismatch: got=(%d, %d, %q) want=(%d, %d, %q)",
			code,
			status,
			message,
			wantCode,
			wantStatus,
			wantMessage,
		)
	}
}

// headerContext builds a mock request context carrying one request header.
func headerContext(key, value string) *httpxmock.Context {
	return httpxmock.NewRequest(http.MethodGet, "/", nil, httpxmock.WithHeader(key, value))
}

func TestWithPrefixTransform(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		prefix string
		text   string
		want   string
	}{
		{name: "standard prefix", prefix: "Bearer", text: "Bearer my-token-123", want: "my-token-123"},
		{name: "scheme is case-insensitive", prefix: "Bearer", text: "bearer my-token-123", want: "my-token-123"},
		{name: "prefix requires whitespace boundary", prefix: "Bearer", text: "BearerToken", want: "BearerToken"},
		{name: "multiple spaces are trimmed", prefix: "Bearer", text: "Bearer   my-token-123  ", want: "my-token-123"},
		{name: "prefix option is trimmed", prefix: " Bearer ", text: "Bearer my-token-123", want: "my-token-123"},
		{name: "missing prefix preserves input", prefix: "Bearer", text: "my-token-123", want: "my-token-123"},
		{name: "empty prefix preserves input", prefix: "", text: "  my-token-123  ", want: "  my-token-123  "},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			opt := newOptions(WithPrefixTransform(tt.prefix))
			got, err := opt.transform(tt.text)
			if err != nil {
				t.Fatalf("transform error: %v", err)
			}
			if got != tt.want {
				t.Fatalf("transform got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestNewAuthMiddleware(t *testing.T) {
	t.Parallel()

	parser := authorizer.ParserFunc[int64, stubClaims](func(ctx context.Context, token string) (stubClaims, error) {
		if token == "valid-token" {
			return stubClaims{uid: 100, subject: "alice", roles: []string{"user"}}, nil
		}
		return stubClaims{}, errors.New("invalid token")
	})

	t.Run("header loader success", func(t *testing.T) {
		mw := NewAuthMiddleware(parser,
			WithHeaderLoader("X-Custom-Auth"),
			WithPrefixTransform("Token"),
		)
		ctx := headerContext("X-Custom-Auth", "Token valid-token")
		next := &httpxmock.Handler{}
		if err := httpxmock.Run(ctx, next.Handle, mw); err != nil {
			t.Fatalf("mw error: %v", err)
		}
		if !next.Called() {
			t.Fatal("the chain did not continue")
		}
		data, ok := authorizer.GetAuthData[int64](ctx.Context())
		if !ok || data.UID != 100 {
			t.Fatalf("auth data UID = %d, want 100", data.UID)
		}
	})

	t.Run("cookie loader success", func(t *testing.T) {
		mw := NewAuthMiddleware(parser, WithCookieLoader("session_id"))
		ctx := httpxmock.NewRequest(http.MethodGet, "/", nil,
			httpxmock.WithCookie(&http.Cookie{Name: "session_id", Value: "valid-token"}))
		next := &httpxmock.Handler{}
		if err := httpxmock.Run(ctx, next.Handle, mw); err != nil {
			t.Fatalf("mw error: %v", err)
		}
		if !next.Called() {
			t.Fatal("the chain did not continue")
		}
	})

	t.Run("invalid token with abort on error", func(t *testing.T) {
		mw := NewAuthMiddleware(parser, WithAbortOnError(true))
		ctx := headerContext(AuthorizationHeader, "invalid-token")
		next := &httpxmock.Handler{}
		err := httpxmock.Run(ctx, next.Handle, mw)
		if err == nil {
			t.Fatal("expected error, got nil")
		}
		_, status, _ := httpx.ParseError(err)
		if status != 401 {
			t.Fatalf("status = %d, want 401", status)
		}
		if next.Called() {
			t.Fatal("the chain continued although the request was aborted")
		}
	})

	t.Run("invalid token without abort on error", func(t *testing.T) {
		mw := NewAuthMiddleware(parser, WithAbortOnError(false))
		ctx := headerContext(AuthorizationHeader, "invalid-token")
		next := &httpxmock.Handler{}
		if err := httpxmock.Run(ctx, next.Handle, mw); err != nil {
			t.Fatalf("expected nil error when abortOnError is false, got: %v", err)
		}
		if !next.Called() {
			t.Fatal("the chain did not continue with abortOnError false")
		}
	})
}

func TestNewOptionsSkipsNilOptions(t *testing.T) {
	t.Parallel()
	opts := newOptions(nil, WithAbortOnError(false), nil, WithLoader(nil))
	if opts.loader == nil || opts.abortOnError {
		t.Fatalf("options = %+v, want the default loader and abortOnError false", opts)
	}
}

func TestAuthLoaderErrorWithoutAbortSkipsParser(t *testing.T) {
	t.Parallel()

	parserCalled := false
	parser := authorizer.ParserFunc[int64, stubClaims](func(context.Context, string) (stubClaims, error) {
		parserCalled = true
		return stubClaims{uid: 1}, nil
	})

	mw := NewAuthMiddleware(
		parser,
		WithLoader(func(httpx.Context) (string, error) {
			return "should-not-parse", errors.New("loader failed")
		}),
		WithAbortOnError(false),
	)
	ctx := httpxmock.New(nil)
	next := &httpxmock.Handler{}
	if err := httpxmock.Run(ctx, next.Handle, mw); err != nil {
		t.Fatalf("mw error = %v, want nil", err)
	}
	if !next.Called() {
		t.Fatal("next handler was not called")
	}
	if parserCalled {
		t.Fatal("parserToken should not be called when loader fails with abortOnError=false")
	}
}

// TestIgnoredServerFailureIsLogged pins that optional authentication does not hide
// an outage: the request goes on as a guest, and what is written with its
// context, the access log included, says why.
func TestIgnoredServerFailureIsLogged(t *testing.T) {
	t.Parallel()

	outage := httpx.InternalServerError(errors.New("redis: connection refused"))
	for name, tc := range map[string]struct {
		loadErr  error
		parseErr error
		want     bool
	}{
		"5xx from the parser":   {parseErr: outage, want: true},
		"5xx from the loader":   {loadErr: outage, want: true},
		"403 from the parser":   {parseErr: httpx.NewWithStatus(http.StatusForbidden, "account suspended")},
		"error without status":  {parseErr: errors.New("bad token")},
		"valid token, no error": {},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			mw := NewAuthMiddleware(
				authorizer.ParserFunc[int64, stubClaims](func(context.Context, string) (stubClaims, error) {
					return stubClaims{uid: 1}, tc.parseErr
				}),
				WithLoader(func(httpx.Context) (string, error) { return "token", tc.loadErr }),
				WithAbortOnError(false),
			)
			ctx := httpxmock.New(nil)
			next := &httpxmock.Handler{}
			if err := httpxmock.Run(ctx, next.Handle, mw); err != nil {
				t.Fatalf("mw error = %v, want nil", err)
			}
			if !next.Called() {
				t.Fatal("the chain did not continue")
			}
			attrs := log.AttrsFromContext(ctx.Context())
			got := slices.ContainsFunc(attrs, func(a log.Attr) bool { return a.Key == "auth_error" })
			if got != tc.want {
				t.Fatalf("auth_error logged = %t, want %t (attrs %v)", got, tc.want, attrs)
			}
		})
	}
}

// TestUnauthorizedErrorKeepsExplicitStatus pins that only errors without a
// status of their own become 401. A session store that is down answers with its
// own 500, and a suspended account with its own 403; neither is a bad token.
func TestUnauthorizedErrorKeepsExplicitStatus(t *testing.T) {
	for name, tc := range map[string]struct {
		err  error
		want int32
	}{
		"500 from the parser": {httpx.InternalServerError(errors.New("redis: connection refused")), http.StatusInternalServerError},
		"403 from the parser": {httpx.NewWithStatus(http.StatusForbidden, "account suspended"), http.StatusForbidden},
		"plain error":         {errors.New("bad token"), http.StatusUnauthorized},
	} {
		_, status, _ := httpx.ParseError(unauthorizedError(tc.err))
		if status != tc.want {
			t.Errorf("%s: status = %d, want %d", name, status, tc.want)
		}
	}
}

func TestBareBearerAndNoDouble401Wrap(t *testing.T) {
	t.Parallel()

	parserCalled := false
	sentinel401 := httpx.UnauthorizedError(errors.New("custom-401"), "custom message")
	parser := authorizer.ParserFunc[int64, stubClaims](func(context.Context, string) (stubClaims, error) {
		parserCalled = true
		return stubClaims{}, sentinel401
	})

	mw := NewAuthMiddleware(parser, WithPrefixTransform(AuthorizationPrefixBearer))
	for _, hdr := range []string{"Bearer", "bearer   "} {
		ctx := headerContext(AuthorizationHeader, hdr)
		err := httpxmock.Run(ctx, (&httpxmock.Handler{}).Handle, mw)
		if !errors.Is(err, authorizer.TokenNotFoundError) {
			t.Fatalf("header %q: err = %v, want TokenNotFoundError", hdr, err)
		}
		if parserCalled {
			t.Fatalf("parser called for bare prefix %q", hdr)
		}
	}

	err := httpxmock.Run(headerContext(AuthorizationHeader, "Bearer real-tok"), (&httpxmock.Handler{}).Handle, mw)
	if !errors.Is(err, sentinel401) {
		t.Fatalf("err = %v, want sentinel401", err)
	}
	if err != sentinel401 {
		t.Fatalf("401 error was double-wrapped: got %#v, want %#v", err, sentinel401)
	}
}

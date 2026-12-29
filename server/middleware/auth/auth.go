package auth

import (
	"errors"
	"net/http"
	"strings"

	"github.com/go-sphere/httpx"
	"github.com/go-sphere/sphere/log"
	"github.com/go-sphere/sphere/server/auth/authorizer"
)

const (
	// AuthorizationHeader is the standard HTTP header for authentication tokens.
	AuthorizationHeader = "Authorization"
	// AuthorizationPrefixBearer is the standard Bearer token prefix.
	AuthorizationPrefixBearer = "Bearer"
)

func parserToken[T authorizer.UID, C authorizer.Claims[T]](ctx httpx.Context, token string, transform func(text string) (string, error), parser authorizer.Parser[T, C]) error {
	if token == "" {
		return authorizer.TokenNotFoundError
	}
	if transform != nil {
		tranToken, err := transform(token)
		if err != nil {
			return err
		}
		if tranToken == "" {
			return authorizer.TokenNotFoundError
		}
		token = tranToken
	}
	claims, err := parser.ParseToken(ctx.Context(), token)
	if err != nil {
		return err
	}

	var data authorizer.Data[T]
	// The identity is mandatory: without it a zero UID would be stored as a valid
	// authenticated user and pass every downstream ownership check. Enforce it
	// here too rather than trusting every Claims implementation to do so.
	data.UID, err = claims.GetUID()
	if err != nil {
		return err
	}
	var zero T
	if data.UID == zero {
		return authorizer.MissingUIDError
	}
	// Subject and roles are optional. Implementations that cannot supply them leave
	// the zero value, which only ever narrows what the request is allowed to do.
	if subject, e := claims.GetSubject(); e == nil {
		data.Subject = subject
	}
	if roles, e := claims.GetRoles(); e == nil {
		data.Roles = roles
	}
	ctx.SetContext(authorizer.WithAuthData[T](ctx.Context(), data))
	return nil
}

type options struct {
	loader       func(ctx httpx.Context) (string, error)
	transform    func(text string) (string, error)
	abortOnError bool
}

func newOptions(opts ...Option) *options {
	defaults := &options{
		loader: func(ctx httpx.Context) (string, error) {
			return ctx.Header(AuthorizationHeader), nil
		},
		abortOnError: true,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(defaults)
		}
	}
	return defaults
}

// Option configures token loading, rewriting, and abort-on-error behavior for NewAuthMiddleware.
// A nil Option is ignored.
type Option func(*options)

// WithLoader replaces the default loader that reads the Authorization header.
// A nil loader is ignored, keeping the current loader.
// A loader error rejects the request with 401 unless WithAbortOnError(false)
// is set; an empty token is treated as missing. The last non-nil loader option wins.
func WithLoader(f func(ctx httpx.Context) (string, error)) Option {
	return func(opts *options) {
		if f == nil {
			return
		}
		opts.loader = f
	}
}

// WithHeaderLoader loads the token from the named request header.
func WithHeaderLoader(header string) Option {
	return WithLoader(func(ctx httpx.Context) (string, error) {
		return ctx.Header(header), nil
	})
}

// WithCookieLoader loads the token from the named cookie. A missing cookie is an error.
//
// A browser sends the cookie with requests other sites start, and a JSON body is
// no protection: BindJSON does not look at the Content-Type, so a plain HTML form
// can post one without a CORS preflight. Set the cookie with SameSite, and refuse
// cross-origin writes in front of the routes that use it:
//
//	guard := http.NewCrossOriginProtection()
//	router.Use(stdx.AdaptStdMiddleware(guard.Handler))
//
// A frontend on another origin has to be named with guard.AddTrustedOrigin.
func WithCookieLoader(cookieName string) Option {
	return WithLoader(func(ctx httpx.Context) (string, error) {
		return ctx.Cookie(cookieName)
	})
}

// WithTransform rewrites the loaded token before ParseToken. A transform error
// rejects the request, and an empty result is treated as a missing token. It
// replaces any earlier WithTransform or WithPrefixTransform.
func WithTransform(f func(text string) (string, error)) Option {
	return func(opts *options) {
		opts.transform = f
	}
}

// WithPrefixTransform strips prefix+" " when the token starts with it.
// The match is case-insensitive: HTTP auth schemes ("Bearer") are defined as
// case-insensitive, and compliant clients may send "bearer <token>".
// A missing prefix is not an error; the raw string is parsed.
func WithPrefixTransform(prefix string) Option {
	prefix = strings.TrimSpace(prefix)
	spaced := ""
	if len(prefix) > 0 {
		spaced = prefix + " "
	}
	return WithTransform(func(text string) (string, error) {
		if len(prefix) > 0 {
			if strings.EqualFold(strings.TrimSpace(text), prefix) {
				return "", nil
			}
			if len(text) >= len(spaced) && strings.EqualFold(text[:len(spaced)], spaced) {
				text = strings.TrimSpace(text[len(spaced):])
			}
		}
		return text, nil
	})
}

// WithAbortOnError controls whether authentication failures should abort the request.
// When set to false, authentication errors are ignored and the request continues.
// Requests with a valid token still get auth data; others continue without it, so
// handlers must check for it (authorizer.ContextUtils reports NeedLoginError).
// An ignored error with a 5xx status, such as a session store that is down, is
// attached to the request context as the log attr "auth_error", so the access
// log shows why the caller became a guest.
// The default is true.
func WithAbortOnError(abort bool) Option {
	return func(opts *options) {
		opts.abortOnError = abort
	}
}

// unauthorizedError makes err a 401 unless it already carries an explicit
// status, which is kept: a parser backed by a session store that fails with a
// 500, or one that answers 403 for a suspended account, must not be reported to
// the client as a bad credential.
func unauthorizedError(err error) error {
	if _, ok := errors.AsType[httpx.StatusError](err); ok {
		return err
	}
	if messageErr, ok := errors.AsType[httpx.MessageError](err); ok {
		return httpx.UnauthorizedError(err, messageErr.GetMessage())
	}
	return httpx.UnauthorizedError(err)
}

// noteServerFailure attaches err to the log attrs of the request when it carries
// a 5xx status. Anonymous callers and bad tokens are expected where
// authentication is optional; an outage is not, and nothing else would show it.
func noteServerFailure(ctx httpx.Context, err error) {
	if statusErr, ok := errors.AsType[httpx.StatusError](err); ok && statusErr.GetStatus() >= http.StatusInternalServerError {
		ctx.SetContext(log.ContextWithAttrs(ctx.Context(), log.String("auth_error", err.Error())))
	}
}

// NewAuthMiddleware parses a request token with parser and stores authorizer.Data on the context.
//
// For each request it loads the token (Authorization header by default), applies
// the configured transform, calls parser.ParseToken with the request context,
// and stores UID, Subject, and Roles. The request is rejected with a 401 error
// (keeping the underlying error's user-facing message, and any explicit status
// it already carries) when loading fails, the
// token is empty (authorizer.TokenNotFoundError), parsing fails, or GetUID
// fails or yields a zero UID (authorizer.MissingUIDError). GetSubject and
// GetRoles errors leave those fields empty instead.
//
// With WithAbortOnError(false), every failure is ignored and the request
// continues without auth data; see there for what is logged. The parser must be
// safe for concurrent use.
func NewAuthMiddleware[T authorizer.UID, C authorizer.Claims[T]](parser authorizer.Parser[T, C], options ...Option) httpx.Middleware {
	opts := newOptions(options...)
	return func(next httpx.Handler) httpx.Handler {
		return func(ctx httpx.Context) error {
			token, err := opts.loader(ctx)
			if err != nil {
				if opts.abortOnError {
					return unauthorizedError(err)
				}
				noteServerFailure(ctx, err)
				return next(ctx)
			}
			if err = parserToken(ctx, token, opts.transform, parser); err != nil {
				if opts.abortOnError {
					return unauthorizedError(err)
				}
				noteServerFailure(ctx, err)
			}
			return next(ctx)
		}
	}
}

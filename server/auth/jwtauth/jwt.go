package jwtauth

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"

	"github.com/go-sphere/httpx"
	"github.com/golang-jwt/jwt/v5"
)

type options struct {
	signingMethod jwt.SigningMethod
}

// Option is a functional option for configuring JWT authentication.
// A nil Option is ignored.
type Option func(*options)

// WithSigningMethod sets the JWT signing method for token generation and verification.
// A nil method is ignored, keeping the current signing method.
// The key is always the secret bytes passed to NewJwtAuth, so only HMAC methods
// (jwt.SigningMethodHS256, HS384, HS512) work; asymmetric methods fail when a
// token is generated or parsed. Tokens signed with any other algorithm are
// rejected by ParseToken.
func WithSigningMethod(method jwt.SigningMethod) Option {
	return func(opts *options) {
		if method != nil {
			opts.signingMethod = method
		}
	}
}

func newOptions(opts ...Option) options {
	defaults := options{
		signingMethod: jwt.SigningMethodHS256,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&defaults)
		}
	}
	return defaults
}

// JwtAuth provides JWT token generation and verification functionality.
// It is parameterized by the claims type for type safety.
//
// Construct it with NewJwtAuth; the zero value has no secret and must not be
// used. A JwtAuth is immutable after construction and safe for concurrent use.
type JwtAuth[T jwt.Claims] struct {
	secret        []byte
	signingMethod jwt.SigningMethod
}

// NewJwtAuth creates a new JWT authenticator with the specified secret and options.
// The default signing method is HMAC-SHA256.
//
// An empty secret panics: HMAC signs and verifies happily with a zero-length
// key, so a missing config value would otherwise produce an auth system whose
// tokens anyone can forge, with no error surfaced anywhere.
func NewJwtAuth[T jwt.Claims](secret string, options ...Option) *JwtAuth[T] {
	if secret == "" {
		panic("jwtauth: empty secret")
	}
	opts := newOptions(options...)
	ja := &JwtAuth[T]{
		secret:        []byte(secret),
		signingMethod: opts.signingMethod,
	}
	return ja
}

// keyFunc validates the token's signing method and returns the secret key for verification.
func (g *JwtAuth[T]) keyFunc(token *jwt.Token) (any, error) {
	if token.Method.Alg() != g.signingMethod.Alg() {
		return nil, fmt.Errorf("unexpected signing method: %s", token.Method.Alg())
	}
	return g.secret, nil
}

// GenerateToken creates a signed JWT token from the provided claims.
// It does not set expiry; put ExpiresAt in claims (NewRBACClaims does), because
// ParseToken rejects tokens without an exp claim.
// ctx is currently unused.
func (g *JwtAuth[T]) GenerateToken(ctx context.Context, claims T) (string, error) {
	token, err := jwt.NewWithClaims(g.signingMethod, claims).SignedString(g.secret)
	if err != nil {
		return "", err
	}
	return token, nil
}

// ParseToken parses and validates a signed JWT token, returning the claims.
// It handles both direct jwt.Claims types and custom structs, using JSON
// marshaling/unmarshaling for struct conversion when necessary.
//
// Every error is an httpx.StatusError with status 401 wrapping a golang-jwt
// error, so a handler that returns it unchanged (for example a refresh
// endpoint given an expired token) renders 401 rather than 500. The wrapped
// error is testable with errors.Is against values such as jwt.ErrTokenExpired,
// jwt.ErrTokenNotValidYet, jwt.ErrTokenMalformed, and
// jwt.ErrTokenSignatureInvalid, when the token is malformed, signed with a
// different algorithm or secret, or outside its exp/nbf window. A token
// without an exp claim is rejected with jwt.ErrTokenRequiredClaimMissing, so a
// token minted without expiry never validates forever. The returned
// claims must not be trusted when err is non-nil. ctx is currently unused.
func (g *JwtAuth[T]) ParseToken(ctx context.Context, signedToken string) (T, error) {
	claims, err := g.parseToken(signedToken)
	if err != nil {
		var zero T
		return zero, httpx.UnauthorizedError(err)
	}
	return claims, nil
}

func (g *JwtAuth[T]) parseToken(signedToken string) (T, error) {
	var claims T
	// Although the second parameter in jwt.ParseWithClaims requires a jwt.Claims type,
	// when claims is a struct type, directly passing it for parsing will result in the following error:
	// > token is malformed: could not JSON decode claim: json: cannot unmarshal object into Go value of type jwt.Claims
	// Therefore, you must pass a pointer to claims, and also ensure that *T is of type jwt.Claims.
	if jwtClaims, ok := any(&claims).(jwt.Claims); ok {
		_, err := jwt.ParseWithClaims(signedToken, jwtClaims, g.keyFunc, jwt.WithExpirationRequired())
		if err != nil {
			return claims, err
		}
		return claims, nil
	}
	// Otherwise T is a pointer type. Verify the signature first, on a MapClaims
	// view decoded with json.Decoder so a forged payload fails HMAC before the
	// trailing-byte check, then unmarshal the single JSON payload directly into
	// T and validate it through T's own jwt.Claims methods, which is what the
	// branch above does for a value type.
	if _, err := jwt.Parse(signedToken, g.keyFunc, jwt.WithoutClaimsValidation(), jwt.WithJSONNumber()); err != nil {
		return claims, err
	}
	payload, err := decodeSingleJSONPayload(signedToken)
	if err != nil {
		return claims, err
	}
	if err := json.Unmarshal(payload, &claims); err != nil {
		return claims, fmt.Errorf("%w: could not JSON decode claim: %w", jwt.ErrTokenMalformed, err)
	}
	// A JSON null payload leaves a pointer T nil, with no claims to validate.
	if v := reflect.ValueOf(&claims).Elem(); (v.Kind() == reflect.Pointer || v.Kind() == reflect.Interface) && v.IsNil() {
		return claims, fmt.Errorf("%w: %w", jwt.ErrTokenInvalidClaims, jwt.ErrTokenRequiredClaimMissing)
	}
	if err := jwt.NewValidator(jwt.WithExpirationRequired()).Validate(claims); err != nil {
		return claims, fmt.Errorf("%w: %w", jwt.ErrTokenInvalidClaims, err)
	}
	return claims, nil
}

// decodeSingleJSONPayload returns the decoded payload bytes when the token
// payload segment is a single valid JSON value. golang-jwt decodes the payload
// with a json.Decoder when WithJSONNumber is set, which stops after the first
// value and ignores trailing bytes, unlike the json.Unmarshal path used
// otherwise. The signature is still verified by the parser before this runs.
func decodeSingleJSONPayload(signedToken string) ([]byte, error) {
	parts := strings.Split(signedToken, ".")
	if len(parts) != 3 {
		return nil, fmt.Errorf("%w: payload is not a single JSON value", jwt.ErrTokenMalformed)
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil || !json.Valid(payload) {
		return nil, fmt.Errorf("%w: payload is not a single JSON value", jwt.ErrTokenMalformed)
	}
	return payload, nil
}

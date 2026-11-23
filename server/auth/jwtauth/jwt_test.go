package jwtauth

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"math"
	"net/http"
	"testing"
	"time"

	"github.com/go-sphere/httpx"
	"github.com/go-sphere/sphere/server/auth/authorizer"
	"github.com/golang-jwt/jwt/v5"
)

func TestJwtAuth_GenerateToken(t *testing.T) {
	claims := NewRBACClaims[int64](12345, "test-subject", []string{"admin", "user"}, time.Now().Add(1*time.Hour))
	jwtAuth := NewJwtAuth[RBACClaims[int64]]("secret")
	token, err := jwtAuth.GenerateToken(context.Background(), claims)
	if err != nil {
		t.Fatalf("failed to generate token: %v", err)
	}
	parsedClaims, err := jwtAuth.ParseToken(context.Background(), token)
	if err != nil {
		t.Fatalf("failed to parse token: %v", err)
	}
	if parsedClaims.UID != claims.UID {
		t.Errorf("expected UID %d, got %d", claims.UID, parsedClaims.UID)
	}
	if len(parsedClaims.Roles) != len(claims.Roles) {
		t.Errorf("expected roles %v, got %v", claims.Roles, parsedClaims.Roles)
	}
	for i, role := range claims.Roles {
		if parsedClaims.Roles[i] != role {
			t.Errorf("expected role %s, got %s", role, parsedClaims.Roles[i])
		}
	}
	if parsedClaims.Subject != claims.Subject {
		t.Errorf("expected subject %s, got %s", claims.Subject, parsedClaims.Subject)
	}

	jwtAuth2 := NewJwtAuth[RBACClaims[int64]]("secret", WithSigningMethod(jwt.SigningMethodHS512))
	_, err = jwtAuth2.ParseToken(context.Background(), token)
	if err == nil {
		t.Error("expected error, got nil")
	}
}

// TestJwtAuth_MalformedTokens tests parsing of adversarial and malformed tokens.
func TestJwtAuth_MalformedTokens(t *testing.T) {
	t.Parallel()

	auth := NewJwtAuth[RBACClaims[int64]]("super-secret")

	// Valid token for reference
	validClaims := NewRBACClaims[int64](999, "alice", []string{"admin"}, time.Now().Add(time.Hour))
	validToken, err := auth.GenerateToken(context.Background(), validClaims)
	if err != nil {
		t.Fatalf("GenerateToken: %v", err)
	}

	malformedTokens := []struct {
		name  string
		token string
	}{
		{name: "empty token", token: ""},
		{name: "single dot", token: "."},
		{name: "two dots", token: ".."},
		{name: "three dots", token: "..."},
		{name: "garbage text", token: "not-a-jwt-token-at-all"},
		{name: "non-base64 header", token: "???." + validToken},
		{name: "non-base64 payload", token: "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.???." + "sig"},
		{name: "non-json payload", token: "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9." + base64.RawURLEncoding.EncodeToString([]byte("invalid json")) + ".sig"},
		{name: "corrupted signature", token: validToken[:len(validToken)-4] + "AAAA"},
		{name: "truncated token", token: validToken[:len(validToken)/2]},
		{name: "extra segment", token: validToken + ".extra_segment"},
	}

	for _, tc := range malformedTokens {
		t.Run(tc.name, func(t *testing.T) {
			_, err := auth.ParseToken(context.Background(), tc.token)
			if err == nil {
				t.Errorf("ParseToken(%q) succeeded, expected error", tc.token)
			}
		})
	}
}

// TestJwtAuth_AlgorithmMismatchAndNoneAttack tests attack scenarios where
// the signing algorithm is altered or set to none.
func TestJwtAuth_AlgorithmMismatchAndNoneAttack(t *testing.T) {
	t.Parallel()

	secret := "shared-secret"
	authHS256 := NewJwtAuth[RBACClaims[int64]](secret, WithSigningMethod(jwt.SigningMethodHS256))
	authHS512 := NewJwtAuth[RBACClaims[int64]](secret, WithSigningMethod(jwt.SigningMethodHS512))

	// Generate token with HS512
	claims := NewRBACClaims[int64](123, "sub", []string{"user"}, time.Now().Add(time.Hour))
	tokenHS512, err := authHS512.GenerateToken(context.Background(), claims)
	if err != nil {
		t.Fatalf("GenerateToken: %v", err)
	}

	// Verify with HS256 auth -> MUST fail
	_, err = authHS256.ParseToken(context.Background(), tokenHS512)
	if err == nil {
		t.Error("ParseToken with algorithm mismatch must fail, got nil error")
	}

	// Craft 'none' algorithm token
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`))
	payload := base64.RawURLEncoding.EncodeToString([]byte(`{"uid":123,"sub":"admin","roles":["admin"]}`))
	noneToken := header + "." + payload + "."

	_, err = authHS256.ParseToken(context.Background(), noneToken)
	if err == nil {
		t.Error("ParseToken with 'none' algorithm must fail, got nil error")
	}
}

// TestJwtAuth_TemporalConstraints tests expired tokens and future nbf tokens.
func TestJwtAuth_TemporalConstraints(t *testing.T) {
	t.Parallel()

	auth := NewJwtAuth[RBACClaims[int64]]("secret")

	// 1. Expired token
	expiredClaims := RBACClaims[int64]{
		RegisteredClaims: jwt.RegisteredClaims{
			Subject:   "expired-user",
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(-10 * time.Minute)),
			NotBefore: jwt.NewNumericDate(time.Now().Add(-20 * time.Minute)),
		},
		UID: 101,
	}
	expiredToken, err := auth.GenerateToken(context.Background(), expiredClaims)
	if err != nil {
		t.Fatalf("GenerateToken: %v", err)
	}

	_, err = auth.ParseToken(context.Background(), expiredToken)
	if err == nil {
		t.Error("ParseToken on expired token must return error, got nil")
	}

	// 2. Future NotBefore token
	futureClaims := RBACClaims[int64]{
		RegisteredClaims: jwt.RegisteredClaims{
			Subject:   "future-user",
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(2 * time.Hour)),
			NotBefore: jwt.NewNumericDate(time.Now().Add(1 * time.Hour)),
		},
		UID: 102,
	}
	futureToken, err := auth.GenerateToken(context.Background(), futureClaims)
	if err != nil {
		t.Fatalf("GenerateToken: %v", err)
	}

	_, err = auth.ParseToken(context.Background(), futureToken)
	if err == nil {
		t.Error("ParseToken on future nbf token must return error, got nil")
	}
}

func TestJwtAuth_RejectsExpiredTokenWithoutImplicitLeeway(t *testing.T) {
	t.Parallel()

	auth := NewJwtAuth[RBACClaims[int64]]("secret")

	justExpired := RBACClaims[int64]{
		RegisteredClaims: jwt.RegisteredClaims{
			Subject:   "skewed-user",
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(-time.Second)),
			NotBefore: jwt.NewNumericDate(time.Now().Add(-time.Minute)),
		},
		UID: 103,
	}
	token, err := auth.GenerateToken(context.Background(), justExpired)
	if err != nil {
		t.Fatalf("GenerateToken: %v", err)
	}
	if _, err := auth.ParseToken(context.Background(), token); err == nil {
		t.Error("ParseToken accepted an expired token")
	}
}

// TestJwtAuth_RejectsTokenWithoutExpiry pins that a token minted without exp
// does not validate forever.
func TestJwtAuth_RejectsTokenWithoutExpiry(t *testing.T) {
	t.Parallel()

	auth := NewJwtAuth[RBACClaims[int64]]("secret")
	token, err := auth.GenerateToken(context.Background(), RBACClaims[int64]{UID: 1})
	if err != nil {
		t.Fatalf("GenerateToken: %v", err)
	}
	if _, err := auth.ParseToken(context.Background(), token); !errors.Is(err, jwt.ErrTokenRequiredClaimMissing) {
		t.Errorf("ParseToken err = %v, want ErrTokenRequiredClaimMissing", err)
	}

}

func TestJwtAuth_PointerClaims(t *testing.T) {
	auth := NewJwtAuth[*RBACClaims[int64]]("secret")
	claims := NewRBACClaims[int64](42, "alice", []string{"admin"}, time.Now().Add(time.Hour))
	token, err := auth.GenerateToken(t.Context(), &claims)
	if err != nil {
		t.Fatal(err)
	}
	got, err := auth.ParseToken(t.Context(), token)
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || got.UID != claims.UID {
		t.Fatalf("claims = %+v, want UID %d", got, claims.UID)
	}
}

// TestJwtAuth_PointerClaimsPreserveNumbers pins that the map-decoding path used
// for pointer claims types keeps integers above 2^53 exact instead of rounding
// them through float64.
func TestJwtAuth_PointerClaimsPreserveNumbers(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	exp := time.Now().Add(time.Hour)

	t.Run("int64", func(t *testing.T) {
		t.Parallel()

		auth := NewJwtAuth[*RBACClaims[int64]]("secret")
		for _, uid := range []int64{1234567890123456789, math.MaxInt64, 42, -1234567890123456789} {
			claims := NewRBACClaims[int64](uid, "alice", []string{"admin"}, exp)
			token, err := auth.GenerateToken(ctx, &claims)
			if err != nil {
				t.Fatalf("GenerateToken: %v", err)
			}
			got, err := auth.ParseToken(ctx, token)
			if err != nil {
				t.Fatalf("ParseToken: %v", err)
			}
			if got == nil || got.UID != uid {
				t.Errorf("UID = %+v, want %d", got, uid)
			}
			if got != nil && (got.Subject != "alice" || len(got.Roles) != 1 || got.Roles[0] != "admin") {
				t.Errorf("claims = %+v, want subject alice and roles [admin]", got)
			}
		}
	})

	t.Run("uint64", func(t *testing.T) {
		t.Parallel()

		auth := NewJwtAuth[*RBACClaims[uint64]]("secret")
		const uid uint64 = math.MaxUint64
		claims := NewRBACClaims[uint64](uid, "alice", nil, exp)
		token, err := auth.GenerateToken(ctx, &claims)
		if err != nil {
			t.Fatalf("GenerateToken: %v", err)
		}
		got, err := auth.ParseToken(ctx, token)
		if err != nil {
			t.Fatalf("ParseToken: %v", err)
		}
		if got == nil || got.UID != uid {
			t.Errorf("UID = %+v, want %d", got, uid)
		}
	})

	t.Run("string", func(t *testing.T) {
		t.Parallel()

		auth := NewJwtAuth[*RBACClaims[string]]("secret")
		claims := NewRBACClaims[string]("1234567890123456789", "alice", nil, exp)
		token, err := auth.GenerateToken(ctx, &claims)
		if err != nil {
			t.Fatalf("GenerateToken: %v", err)
		}
		got, err := auth.ParseToken(ctx, token)
		if err != nil {
			t.Fatalf("ParseToken: %v", err)
		}
		if got == nil || got.UID != "1234567890123456789" {
			t.Errorf("UID = %+v, want 1234567890123456789", got)
		}
	})

	t.Run("float field", func(t *testing.T) {
		t.Parallel()

		type scored struct {
			jwt.RegisteredClaims
			Score float64 `json:"score"`
			Count int     `json:"count"`
		}
		auth := NewJwtAuth[*scored]("secret")
		token, err := auth.GenerateToken(ctx, &scored{
			RegisteredClaims: jwt.RegisteredClaims{ExpiresAt: jwt.NewNumericDate(exp)},
			Score:            0.125,
			Count:            7,
		})
		if err != nil {
			t.Fatalf("GenerateToken: %v", err)
		}
		got, err := auth.ParseToken(ctx, token)
		if err != nil {
			t.Fatalf("ParseToken: %v", err)
		}
		if got == nil || got.Score != 0.125 || got.Count != 7 {
			t.Errorf("claims = %+v, want score 0.125 and count 7", got)
		}
	})
}

func TestJwtAuth_MissingUIDClaims(t *testing.T) {
	t.Parallel()

	authInt := NewJwtAuth[RBACClaims[int64]]("secret")
	authStr := NewJwtAuth[RBACClaims[string]]("secret")

	// 1. Token with zero int64 UID
	zeroIntClaims := NewRBACClaims[int64](0, "zero-user", []string{"user"}, time.Now().Add(time.Hour))
	tokenZeroInt, err := authInt.GenerateToken(context.Background(), zeroIntClaims)
	if err != nil {
		t.Fatalf("GenerateToken: %v", err)
	}

	parsedInt, err := authInt.ParseToken(context.Background(), tokenZeroInt)
	if err != nil {
		t.Fatalf("ParseToken succeeded: %v", err)
	}
	if _, err := parsedInt.GetUID(); !errors.Is(err, authorizer.MissingUIDError) {
		t.Fatalf("expected MissingUIDError, got %v", err)
	}

	// 2. Token with empty string UID
	zeroStrClaims := NewRBACClaims[string]("", "zero-str-user", []string{"user"}, time.Now().Add(time.Hour))
	tokenZeroStr, err := authStr.GenerateToken(context.Background(), zeroStrClaims)
	if err != nil {
		t.Fatalf("GenerateToken: %v", err)
	}

	parsedStr, err := authStr.ParseToken(context.Background(), tokenZeroStr)
	if err != nil {
		t.Fatalf("ParseToken succeeded: %v", err)
	}
	if _, err := parsedStr.GetUID(); !errors.Is(err, authorizer.MissingUIDError) {
		t.Fatalf("expected MissingUIDError, got %v", err)
	}
}

// TestNewJwtAuthRejectsEmptySecret pins the fail-fast guard: HMAC signs and
// verifies happily with a zero-length key, so an empty secret would otherwise
// yield tokens anyone can forge with no error anywhere.
func TestNewJwtAuthRejectsEmptySecret(t *testing.T) {
	t.Parallel()

	defer func() {
		if recover() == nil {
			t.Fatal(`NewJwtAuth("") must panic`)
		}
	}()
	NewJwtAuth[RBACClaims[int64]]("")
}

// TestJwtAuth_ParseErrorsAreUnauthorized pins that every ParseToken failure
// renders as 401 through the httpx error parser while still matching the
// golang-jwt sentinel with errors.Is.
func TestJwtAuth_ParseErrorsAreUnauthorized(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	auth := NewJwtAuth[RBACClaims[int64]]("secret")
	other := NewJwtAuth[RBACClaims[int64]]("other-secret")

	expired, err := auth.GenerateToken(ctx, NewRBACClaims[int64](1, "s", nil, time.Now().Add(-time.Hour)))
	if err != nil {
		t.Fatalf("GenerateToken: %v", err)
	}
	foreign, err := other.GenerateToken(ctx, NewRBACClaims[int64](1, "s", nil, time.Now().Add(time.Hour)))
	if err != nil {
		t.Fatalf("GenerateToken: %v", err)
	}
	noExp, err := auth.GenerateToken(ctx, RBACClaims[int64]{UID: 1})
	if err != nil {
		t.Fatalf("GenerateToken: %v", err)
	}

	cases := map[string]struct {
		token string
		want  error
	}{
		"expired":   {expired, jwt.ErrTokenExpired},
		"signature": {foreign, jwt.ErrTokenSignatureInvalid},
		"malformed": {"not-a-jwt", jwt.ErrTokenMalformed},
		"no exp":    {noExp, jwt.ErrTokenRequiredClaimMissing},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := auth.ParseToken(ctx, tc.token)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if _, status, _ := httpx.ParseError(err); status != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401", status)
			}
		})
	}

	// jwt.MapClaims: a value type whose pointer is a jwt.Claims too.
	mapAuth := NewJwtAuth[jwt.MapClaims]("secret")
	_, err = mapAuth.ParseToken(ctx, expired)
	if _, status, _ := httpx.ParseError(err); !errors.Is(err, jwt.ErrTokenExpired) || status != http.StatusUnauthorized {
		t.Fatalf("map claims: err = %v, status = %d, want ErrTokenExpired and 401", err, status)
	}
}

// TestJwtAuth_RejectsTrailingBytesAfterPayload pins that pointer and value
// claims agree on a correctly signed token whose payload has bytes after the
// JSON object.
func TestJwtAuth_RejectsTrailingBytesAfterPayload(t *testing.T) {
	t.Parallel()

	const secret = "secret"
	enc := base64.RawURLEncoding.EncodeToString
	signed := func(payload string) string {
		signingInput := enc([]byte(`{"alg":"HS256","typ":"JWT"}`)) + "." + enc([]byte(payload))
		sig, err := jwt.SigningMethodHS256.Sign(signingInput, []byte(secret))
		if err != nil {
			t.Fatalf("Sign: %v", err)
		}
		return signingInput + "." + enc(sig)
	}
	exp := time.Now().Add(time.Hour).Unix()
	good := fmt.Sprintf(`{"exp":%d,"uid":123}`, exp)

	ctx := context.Background()
	pointerAuth := NewJwtAuth[*RBACClaims[int64]](secret)
	valueAuth := NewJwtAuth[RBACClaims[int64]](secret)

	if got, err := pointerAuth.ParseToken(ctx, signed(good)); err != nil || got.UID != 123 {
		t.Fatalf("pointer ParseToken(valid) = %+v, %v", got, err)
	}
	for _, payload := range []string{good + "garbage", good + good, good + " x"} {
		token := signed(payload)
		if _, err := pointerAuth.ParseToken(ctx, token); !errors.Is(err, jwt.ErrTokenMalformed) {
			t.Errorf("pointer claims accepted payload %q: err = %v", payload, err)
		}
		if _, err := valueAuth.ParseToken(ctx, token); !errors.Is(err, jwt.ErrTokenMalformed) {
			t.Errorf("value claims accepted payload %q: err = %v", payload, err)
		}
	}
}

// altExpiryClaims keeps its expiry under a non-standard name and exposes it
// through GetExpirationTime, the way jwt.Claims lets a type do.
type altExpiryClaims struct {
	Expires int64 `json:"expires"`
}

func (c altExpiryClaims) GetExpirationTime() (*jwt.NumericDate, error) {
	if c.Expires == 0 {
		return nil, nil
	}
	return jwt.NewNumericDate(time.Unix(c.Expires, 0)), nil
}
func (altExpiryClaims) GetIssuedAt() (*jwt.NumericDate, error)  { return nil, nil }
func (altExpiryClaims) GetNotBefore() (*jwt.NumericDate, error) { return nil, nil }
func (altExpiryClaims) GetIssuer() (string, error)              { return "", nil }
func (altExpiryClaims) GetSubject() (string, error)             { return "", nil }
func (altExpiryClaims) GetAudience() (jwt.ClaimStrings, error)  { return nil, nil }

// TestJwtAuth_PointerClaimsValidateThroughTheirOwnMethods pins that a claims
// type is validated the same way whether it is used by value or by pointer.
// The pointer path used to check the registered claims on a generic map view
// of the payload, so it ignored the type's own jwt.Claims methods: it rejected
// a valid token for lacking a literal "exp", and accepted one the type itself
// reports as expired when the payload also carried a future "exp".
func TestJwtAuth_PointerClaimsValidateThroughTheirOwnMethods(t *testing.T) {
	t.Parallel()

	const secret = "secret"
	enc := base64.RawURLEncoding.EncodeToString
	signed := func(payload string) string {
		signingInput := enc([]byte(`{"alg":"HS256","typ":"JWT"}`)) + "." + enc([]byte(payload))
		sig, err := jwt.SigningMethodHS256.Sign(signingInput, []byte(secret))
		if err != nil {
			t.Fatalf("Sign: %v", err)
		}
		return signingInput + "." + enc(sig)
	}
	past := time.Now().Add(-time.Hour).Unix()
	future := time.Now().Add(time.Hour).Unix()

	ctx := context.Background()
	valueAuth := NewJwtAuth[altExpiryClaims](secret)
	pointerAuth := NewJwtAuth[*altExpiryClaims](secret)

	cases := map[string]struct {
		payload string
		want    error
	}{
		"valid":                 {fmt.Sprintf(`{"expires":%d}`, future), nil},
		"expired":               {fmt.Sprintf(`{"expires":%d}`, past), jwt.ErrTokenExpired},
		"expired, stray exp":    {fmt.Sprintf(`{"expires":%d,"exp":%d}`, past, future), jwt.ErrTokenExpired},
		"no expiry":             {`{}`, jwt.ErrTokenRequiredClaimMissing},
		"null payload":          {`null`, jwt.ErrTokenRequiredClaimMissing},
		"wrongly typed expires": {`{"expires":"soon"}`, jwt.ErrTokenMalformed},
	}
	for name, tc := range cases {
		token := signed(tc.payload)
		_, valueErr := valueAuth.ParseToken(ctx, token)
		_, pointerErr := pointerAuth.ParseToken(ctx, token)
		if !errors.Is(valueErr, tc.want) {
			t.Errorf("%s: value claims err = %v, want %v", name, valueErr, tc.want)
		}
		if !errors.Is(pointerErr, tc.want) {
			t.Errorf("%s: pointer claims err = %v, want %v", name, pointerErr, tc.want)
		}
	}
}

// TestNewRBACClaimsToleratesIssuerClockAhead pins that tokens built by
// NewRBACClaims carry no nbf and that iat is not validated, so a server whose
// clock runs behind the issuer's accepts a fresh token instead of answering
// 401 until its clock catches up.
func TestNewRBACClaimsToleratesIssuerClockAhead(t *testing.T) {
	claims := NewRBACClaims[int64](7, "alice", nil, time.Now().Add(time.Hour))
	if claims.NotBefore != nil {
		t.Fatalf("NotBefore = %v, want unset", claims.NotBefore)
	}
	if claims.IssuedAt == nil {
		t.Fatal("IssuedAt is unset")
	}
	// The issuer's clock is a minute ahead of this verifier's.
	claims.IssuedAt = jwt.NewNumericDate(time.Now().Add(time.Minute))

	jwtAuth := NewJwtAuth[RBACClaims[int64]]("secret")
	token, err := jwtAuth.GenerateToken(context.Background(), claims)
	if err != nil {
		t.Fatalf("GenerateToken: %v", err)
	}
	if _, err := jwtAuth.ParseToken(context.Background(), token); err != nil {
		t.Fatalf("ParseToken: %v", err)
	}
}

func TestJwtAuth_NilOptionsAndForgedTrailingPayload(t *testing.T) {
	t.Parallel()

	auth := NewJwtAuth[*RBACClaims[int64]]("secret", nil, WithSigningMethod(nil), nil)
	if auth.signingMethod != jwt.SigningMethodHS256 {
		t.Fatalf("signingMethod = %v, want HS256", auth.signingMethod)
	}

	// Forged signature + invalid trailing JSON must fail HMAC verification first,
	// not leak payload validation ahead of signature check.
	enc := base64.RawURLEncoding.EncodeToString
	forged := enc([]byte(`{"alg":"HS256","typ":"JWT"}`)) + "." +
		enc([]byte(fmt.Sprintf(`{"exp":%d,"uid":1}garbage`, time.Now().Add(time.Hour).Unix()))) + "." +
		enc([]byte("bad-sig"))
	if _, err := auth.ParseToken(context.Background(), forged); !errors.Is(err, jwt.ErrTokenSignatureInvalid) {
		t.Fatalf("forged token err = %v, want ErrTokenSignatureInvalid", err)
	}
}

type validatedPointerClaims struct {
	jwt.RegisteredClaims
	Tenant string `json:"tenant"`
}

func (c *validatedPointerClaims) Validate() error {
	if c.Tenant != "allowed" {
		return errors.New("forbidden tenant")
	}
	return nil
}

func TestJwtAuth_PointerClaimsValidatorAndZeroOnError(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	exp := time.Now().Add(time.Hour)

	auth := NewJwtAuth[*validatedPointerClaims]("secret")
	badTok, err := auth.GenerateToken(ctx, &validatedPointerClaims{
		RegisteredClaims: jwt.RegisteredClaims{ExpiresAt: jwt.NewNumericDate(exp)},
		Tenant:           "denied",
	})
	if err != nil {
		t.Fatalf("GenerateToken(bad): %v", err)
	}
	gotBad, err := auth.ParseToken(ctx, badTok)
	if !errors.Is(err, jwt.ErrTokenInvalidClaims) {
		t.Fatalf("ParseToken(bad) err = %v, want ErrTokenInvalidClaims", err)
	}
	if gotBad != nil {
		t.Fatalf("ParseToken(bad) returned non-nil claims %+v on error", gotBad)
	}

	goodTok, err := auth.GenerateToken(ctx, &validatedPointerClaims{
		RegisteredClaims: jwt.RegisteredClaims{ExpiresAt: jwt.NewNumericDate(exp)},
		Tenant:           "allowed",
	})
	if err != nil {
		t.Fatalf("GenerateToken(good): %v", err)
	}
	gotGood, err := auth.ParseToken(ctx, goodTok)
	if err != nil {
		t.Fatalf("ParseToken(good): %v", err)
	}
	if gotGood == nil || gotGood.Tenant != "allowed" {
		t.Fatalf("ParseToken(good) = %+v, want tenant allowed", gotGood)
	}

	rbacAuth := NewJwtAuth[*RBACClaims[int64]]("secret")
	expiredTok, err := rbacAuth.GenerateToken(ctx, &RBACClaims[int64]{
		RegisteredClaims: jwt.RegisteredClaims{ExpiresAt: jwt.NewNumericDate(time.Now().Add(-time.Hour))},
		UID:              77,
	})
	if err != nil {
		t.Fatalf("GenerateToken(expired): %v", err)
	}
	gotExpired, err := rbacAuth.ParseToken(ctx, expiredTok)
	if err == nil {
		t.Fatal("ParseToken(expired) succeeded, want error")
	}
	if gotExpired != nil {
		t.Fatalf("ParseToken(expired) returned non-nil claims %+v on error", gotExpired)
	}

	roles := []string{"viewer"}
	cloned := NewRBACClaims[int64](1, "alice", roles, exp)
	roles[0] = "admin"
	if len(cloned.Roles) != 1 || cloned.Roles[0] != "viewer" {
		t.Fatalf("cloned.Roles mutated via caller slice: %v", cloned.Roles)
	}
}

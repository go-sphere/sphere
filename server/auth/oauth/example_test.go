package oauth_test

import (
	"context"
	"errors"
	"fmt"
	"net/url"

	"github.com/go-sphere/sphere/server/auth/oauth"
)

// staffProvider shows what a provider that is neither GitHub nor OpenID Connect
// has to implement.
type staffProvider struct{}

func (staffProvider) Name() string { return "staff" }

func (staffProvider) AuthorizeURL(req oauth.Request) string {
	return "https://staff.example.com/authorize?" + url.Values{
		"redirect_uri": {req.RedirectURI},
		"state":        {req.State},
	}.Encode()
}

func (staffProvider) Identify(_ context.Context, _ oauth.Request, code string) (oauth.Identity, error) {
	if code != "good-code" { // a real one asks its token and user endpoints
		return oauth.Identity{}, oauth.ErrRejected
	}
	return oauth.Identity{Subject: "7", Username: "alice"}, nil
}

func Example() {
	client, err := oauth.New("https://app.example.com/oauth/callback", staffProvider{})
	if err != nil {
		fmt.Println(err)
		return
	}

	// The browser goes to attempt.URL and keeps attempt.Secret.
	attempt, err := client.Begin("staff")
	if err != nil {
		fmt.Println(err)
		return
	}
	authorize, err := url.Parse(attempt.URL)
	if err != nil {
		fmt.Println(err)
		return
	}
	fmt.Println("redirect:", authorize.Query().Get("redirect_uri"))

	// It comes back with a code and the state it was sent with.
	callback := oauth.Callback{Code: "good-code", State: authorize.Query().Get("state")}
	who, err := client.Complete(context.Background(), "staff", attempt.Secret, callback)
	fmt.Println(who.Provider, who.Subject, who.Username, err)

	// In a browser that did not start the sign-in the same callback is worthless.
	other, err := client.Begin("staff")
	if err != nil {
		fmt.Println(err)
		return
	}
	_, err = client.Complete(context.Background(), "staff", other.Secret, callback)
	fmt.Println("foreign callback:", errors.Is(err, oauth.ErrInvalidState))
	// Output:
	// redirect: https://app.example.com/oauth/callback/staff
	// staff 7 alice <nil>
	// foreign callback: true
}

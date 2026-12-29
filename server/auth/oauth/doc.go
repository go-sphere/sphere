// Package oauth signs users in with an external identity provider: GitHub, or
// any OpenID Connect provider such as Google or Keycloak. It proves who the user
// is and stops there; accounts, permissions and the session are the
// application's. It is not an authorization server.
//
// The flow is the authorization code flow with PKCE. The server keeps nothing
// between its two halves: [Client.Begin] returns a random secret that stays in
// the browser, and state, PKCE verifier and nonce are derived from it. Any
// replica can finish what another one started.
//
// # Usage
//
//	import "github.com/go-sphere/sphere/server/auth/oauth"
//
//	client, err := oauth.New("https://app.example.com/oauth/callback",
//		oauth.NewGitHub(clientID, clientSecret))
//
//	// 1. Send the browser to attempt.URL and let it keep attempt.Secret.
//	attempt, err := client.Begin("github")
//
//	// 2. The provider redirects to https://app.example.com/oauth/callback/github
//	//    with code and state, or error, in the query.
//	who, err := client.Complete(ctx, "github", secret, oauth.Callback{
//		Code: code, State: state, Error: providerError,
//	})
//
//	// 3. Look up the account by who.Provider and who.Subject, and issue your own token.
//
// # Rules
//
//   - Register the redirect URL followed by "/" and the provider's name, such as
//     https://app.example.com/oauth/callback/github, with each provider.
//   - The secret is what ties a callback to the browser that started. A page keeps
//     it in sessionStorage and posts it with code and state; a server that
//     redirects keeps it in an HttpOnly, SameSite=Lax cookie. Never put it in a URL.
//   - Take the provider passed to Complete from the callback path. Finishing with
//     another provider than the one that started fails with [ErrInvalidState].
//   - Identify accounts by (Provider, Subject) only. Usernames and email addresses
//     change hands: whoever registers a name that was given up would inherit the
//     account.
//   - The provider's access token is discarded once the identity is read.
//
// A [Client] is safe for concurrent use.
package oauth

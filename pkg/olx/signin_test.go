package olx

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

// signInKind is what tells OLX's two sign-in services apart.
type signInKind struct {
	name, authorize, token string
	// What it answers a refresh token that has lapsed with.
	lapsedStatus int
	isNew        bool
}

var signInKinds = []signInKind{
	{"new", "/authorize", "/oauth/token", http.StatusForbidden, true},
	{"old", "/oauth2/authorize", "/oauth2/token", http.StatusBadRequest, false},
}

// oldSession is an expired session the service gave out.
func (k signInKind) oldSession(client *Client) string {
	if k.isNew {
		return fakeJWTFrom(client.SignIn.URL.String()+"/", "me-uuid", time.Now().Add(-time.Minute))
	}
	return fakeJWT("me-uuid", time.Now().Add(-time.Minute))
}

// fakeSignIn plays one of OLX's sign-in services: a refresh token that has lapsed,
// and a sign-in cookie that still gets a new session, as the website's does.
func fakeSignIn(t *testing.T, kind signInKind, cookieWorks bool) (*Client, *Tokens) {
	t.Helper()
	var challenge, callback string
	var saved Tokens
	var client *Client
	client = newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == kind.authorize:
			query := r.URL.Query()
			if query.Get("prompt") != "none" || query.Get("code_challenge_method") != "S256" ||
				query.Get("client_id") != "client" || query.Get("response_type") != "code" {
				t.Errorf("unexpected authorize %v", query)
			}
			challenge, callback = query.Get("code_challenge"), query.Get("redirect_uri")
			if callback != client.callbackURL() {
				t.Errorf("redirect_uri %q", callback)
			}
			cookie, err := r.Cookie("cognito")
			if !cookieWorks || err != nil || cookie.Value != "session" {
				// Cognito sends you to its sign-in form.
				http.Redirect(w, r, "/login?client_id=client", http.StatusFound)
				return
			}
			http.SetCookie(w, &http.Cookie{Name: "cognito", Value: "renewed", Path: "/"})
			http.SetCookie(w, &http.Cookie{Name: "csrf-state", Value: "", MaxAge: -1})
			http.Redirect(w, r, callback+"?code=the-code&state="+url.QueryEscape(query.Get("state")), http.StatusFound)
		case r.URL.Path == kind.token:
			_ = r.ParseForm()
			switch r.Form.Get("grant_type") {
			case "refresh_token":
				w.WriteHeader(kind.lapsedStatus)
				fmt.Fprint(w, `{"error":"invalid_grant","error_description":"Invalid \"refresh_token\"."}`)
			case "authorization_code":
				verified := sha256.Sum256([]byte(r.Form.Get("code_verifier")))
				if r.Form.Get("code") != "the-code" || r.Form.Get("redirect_uri") != callback ||
					base64.RawURLEncoding.EncodeToString(verified[:]) != challenge || r.Form.Has("client_secret") {
					t.Errorf("unexpected exchange %v", r.Form)
				}
				fmt.Fprint(w, `{"access_token":"new-access","refresh_token":"new-refresh","expires_in":900}`)
			}
		case strings.Contains(r.URL.Path, "oauth") || strings.Contains(r.URL.Path, "authorize"):
			t.Errorf("asked the other service, at %s", r.URL.Path)
			w.WriteHeader(http.StatusUnauthorized)
		default:
			if r.Header.Get("Authorization") != "Bearer new-access" {
				t.Errorf("sent %q", r.Header.Get("Authorization"))
			}
			fmt.Fprint(w, `{"data":[]}`)
		}
	}, Tokens{RefreshToken: "lapsed", ExpiresAt: time.Now().Add(-time.Minute),
		SignInCookie: "cognito=session; csrf-state=x"})
	client.tokens.AccessToken = kind.oldSession(client)
	client.OnTokens = func(tokens Tokens) { saved = tokens }
	return client, &saved
}

func TestLapsedSessionSignsInAgainWithTheSignInCookie(t *testing.T) {
	for _, kind := range signInKinds {
		t.Run(kind.name, func(t *testing.T) {
			client, saved := fakeSignIn(t, kind, true)
			if _, err := client.ListThreads(context.Background()); err != nil {
				t.Fatal(err)
			}
			if saved.AccessToken != "new-access" || saved.RefreshToken != "new-refresh" {
				t.Errorf("new session not saved: %+v", saved)
			}
			if saved.SignInCookie != "cognito=renewed" {
				t.Errorf("sign-in cookie = %q, want the renewed one with the removed one gone", saved.SignInCookie)
			}
		})
	}
}

func TestSessionIsRenewedByTheServiceThatGaveItOut(t *testing.T) {
	for _, kind := range signInKinds {
		t.Run(kind.name, func(t *testing.T) {
			var saved Tokens
			client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case kind.token:
					_ = r.ParseForm()
					if r.Form.Get("grant_type") != "refresh_token" || r.Form.Get("refresh_token") != "first" || r.Form.Get("client_id") != "client" {
						t.Errorf("unexpected refresh %v", r.Form)
					}
					// The new service replaces the refresh token each time.
					fmt.Fprint(w, `{"access_token":"fresh","refresh_token":"second","expires_in":1200}`)
				case "/api/conversations":
					fmt.Fprint(w, `{"data":[]}`)
				default:
					t.Errorf("unexpected %s", r.URL.Path)
					w.WriteHeader(http.StatusUnauthorized)
				}
			}, Tokens{RefreshToken: "first", ExpiresAt: time.Now().Add(-time.Minute), SignInCookie: "a=1"})
			client.tokens.AccessToken = kind.oldSession(client)
			client.OnTokens = func(tokens Tokens) { saved = tokens }
			if _, err := client.ListThreads(context.Background()); err != nil {
				t.Fatal(err)
			}
			if saved.AccessToken != "fresh" || saved.RefreshToken != "second" || saved.SignInCookie != "a=1" {
				t.Errorf("saved %+v", saved)
			}
		})
	}
}

func TestBlockedRenewalDoesntSignOut(t *testing.T) {
	// What guards OLX's site answers with a 403 and a page of its own.
	client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, `<html>Blocked</html>`)
	}, Tokens{RefreshToken: "r", ExpiresAt: time.Now().Add(-time.Minute), SignInCookie: "a=1"})
	client.tokens.AccessToken = signInKinds[0].oldSession(client)
	if _, err := client.ListThreads(context.Background()); err == nil || errors.Is(err, ErrSignedOut) {
		t.Errorf("got %v, want an error that may pass", err)
	}
}

func TestEndedSignInSignsOut(t *testing.T) {
	for _, kind := range signInKinds {
		t.Run(kind.name, func(t *testing.T) {
			client, _ := fakeSignIn(t, kind, false)
			_, err := client.ListThreads(context.Background())
			if !errors.Is(err, ErrSignedOut) {
				t.Fatalf("got %v, want signed out", err)
			}
			if !strings.Contains(err.Error(), "refresh_token") {
				t.Errorf("%q leaves out why the refresh token was refused", err)
			}
		})
	}
}

func TestMergeCookies(t *testing.T) {
	got := mergeCookies("a=1; b=2", []*http.Cookie{
		{Name: "b", Value: "3"}, {Name: "c", Value: "4"}, {Name: "a", MaxAge: -1},
	})
	if got != "b=3; c=4" {
		t.Errorf("got %q", got)
	}
}

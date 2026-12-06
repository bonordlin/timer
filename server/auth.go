// Copyright (C) 2026 Upphandling24
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU General Public License for more details.
//
// You should have received a copy of the GNU General Public License
// along with this program.  If not, see <https://www.gnu.org/licenses/>.

package server

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

const (
	sessionCookie = "wt_session"
	oauthCookie   = "wt_oauth"

	sessionLifetime = 30 * 24 * time.Hour
	oauthLifetime   = 10 * time.Minute

	googleAuthURL  = "https://accounts.google.com/o/oauth2/v2/auth"
	googleTokenURL = "https://oauth2.googleapis.com/token"
)

// returnPath matches the pages a user may be sent back to after logging in:
// the main timer or a named timer.
var returnPath = regexp.MustCompile(`^/([-a-zA-Z0-9]{5,}/)?$`)

// AuthConfig configures who is allowed to control the timers.
type AuthConfig struct {
	ClientID     string // Google OAuth client ID
	ClientSecret string // Google OAuth client secret
	BaseURL      string // public address of the app, e.g. https://timer.example.com
	Domain       string // Google Workspace domain whose accounts may control timers
	Secret       string // key for signing cookies, at least 32 characters
	DevLogin     bool   // allow /auth/dev-login without Google (local development only)
}

// Auth handles Google login and the signed session cookie.
//
// Without a complete configuration nobody can log in, so nobody can control a timer.
type Auth struct {
	cfg      AuthConfig
	logger   *log.Logger
	tokenURL string
	client   *http.Client
	now      func() time.Time
}

type sessionData struct {
	Email   string `json:"e"`
	Expires int64  `json:"x"`
}

type oauthData struct {
	State   string `json:"s"`
	Nonce   string `json:"n"`
	Next    string `json:"r"`
	Expires int64  `json:"x"`
}

type idClaims struct {
	Issuer        string `json:"iss"`
	Audience      string `json:"aud"`
	Expires       int64  `json:"exp"`
	Nonce         string `json:"nonce"`
	Email         string `json:"email"`
	EmailVerified bool   `json:"email_verified"`
	HostedDomain  string `json:"hd"`
}

// NewAuth creates an Auth from the configuration.
func NewAuth(cfg AuthConfig, logger *log.Logger) *Auth {
	cfg.BaseURL = strings.TrimRight(cfg.BaseURL, "/")
	cfg.Domain = strings.ToLower(cfg.Domain)
	// The development login is only ever honoured on a local address.
	cfg.DevLogin = cfg.DevLogin && strings.HasPrefix(cfg.BaseURL, "http://localhost")
	return &Auth{
		cfg:      cfg,
		logger:   logger,
		tokenURL: googleTokenURL,
		client:   &http.Client{Timeout: 10 * time.Second},
		now:      time.Now,
	}
}

// signingReady is true if cookies can be signed safely.
func (a *Auth) signingReady() bool {
	return len(a.cfg.Secret) >= 32 && a.cfg.Domain != ""
}

// googleReady is true if Google login is fully configured.
func (a *Auth) googleReady() bool {
	return a.signingReady() && a.cfg.ClientID != "" && a.cfg.ClientSecret != "" && a.cfg.BaseURL != ""
}

// Warnings describes configuration that is missing.
func (a *Auth) Warnings() []string {
	var w []string
	if !a.signingReady() {
		w = append(w, "APP_SECRET (at least 32 characters) is missing: nobody can control the timers.")
	}
	if !a.googleReady() && !a.cfg.DevLogin {
		w = append(w, "Google login is not configured (GOOGLE_CLIENT_ID, GOOGLE_CLIENT_SECRET, BASE_URL).")
	}
	if a.cfg.DevLogin {
		w = append(w, "DEV_LOGIN is enabled: anyone on this machine can log in at /auth/dev-login.")
	}
	return w
}

// sign serializes a value and appends a signature bound to the given purpose.
func (a *Auth) sign(purpose string, value any) (string, error) {
	data, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	payload := base64.RawURLEncoding.EncodeToString(data)
	return payload + "." + a.mac(purpose, payload), nil
}

func (a *Auth) mac(purpose string, payload string) string {
	h := hmac.New(sha256.New, []byte(a.cfg.Secret))
	h.Write([]byte(purpose + "|" + payload))
	return base64.RawURLEncoding.EncodeToString(h.Sum(nil))
}

// verify checks the signature and decodes the value.
func (a *Auth) verify(purpose string, signed string, value any) error {
	payload, signature, found := strings.Cut(signed, ".")
	if !found || !a.signingReady() || !hmac.Equal([]byte(signature), []byte(a.mac(purpose, payload))) {
		return errors.New("invalid signature")
	}
	data, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, value)
}

func (a *Auth) allowedEmail(email string) bool {
	local, domain, found := strings.Cut(strings.ToLower(email), "@")
	return found && local != "" && domain == a.cfg.Domain
}

// User returns the logged-in user and the time the login expires.
func (a *Auth) User(r *http.Request) (email string, expires time.Time, ok bool) {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return "", time.Time{}, false
	}
	var s sessionData
	if err := a.verify(sessionCookie, c.Value, &s); err != nil {
		return "", time.Time{}, false
	}
	expires = time.Unix(s.Expires, 0)
	if !a.now().Before(expires) || !a.allowedEmail(s.Email) {
		return "", time.Time{}, false
	}
	return s.Email, expires, true
}

func (a *Auth) setCookie(w http.ResponseWriter, name string, value string, path string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name:     name,
		Value:    value,
		Path:     path,
		MaxAge:   maxAge,
		HttpOnly: true,
		Secure:   strings.HasPrefix(a.cfg.BaseURL, "https://"),
		SameSite: http.SameSiteLaxMode,
	})
}

func (a *Auth) startSession(w http.ResponseWriter, email string) error {
	value, err := a.sign(sessionCookie, sessionData{
		Email:   strings.ToLower(email),
		Expires: a.now().Add(sessionLifetime).Unix(),
	})
	if err != nil {
		return err
	}
	a.setCookie(w, sessionCookie, value, "/", int(sessionLifetime.Seconds()))
	return nil
}

func randomString() string {
	b := make([]byte, 24)
	// crypto/rand.Read never returns an error since Go 1.24.
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func safeReturnPath(next string) string {
	if returnPath.MatchString(next) {
		return next
	}
	return "/"
}

func (a *Auth) redirectURI() string {
	return a.cfg.BaseURL + "/auth/google/callback"
}

// handleLogin sends the user to Google.
func (a *Auth) handleLogin(w http.ResponseWriter, r *http.Request) {
	next := safeReturnPath(r.URL.Query().Get("next"))
	if a.cfg.DevLogin && a.signingReady() {
		if err := a.startSession(w, "utvecklare@"+a.cfg.Domain); err != nil {
			a.fail(w, http.StatusInternalServerError, "Inloggningen misslyckades.", err)
			return
		}
		http.Redirect(w, r, next, http.StatusSeeOther)
		return
	}
	if !a.googleReady() {
		a.fail(w, http.StatusServiceUnavailable, "Inloggningen är inte konfigurerad.", nil)
		return
	}
	data := oauthData{
		State:   randomString(),
		Nonce:   randomString(),
		Next:    next,
		Expires: a.now().Add(oauthLifetime).Unix(),
	}
	value, err := a.sign(oauthCookie, data)
	if err != nil {
		a.fail(w, http.StatusInternalServerError, "Inloggningen misslyckades.", err)
		return
	}
	a.setCookie(w, oauthCookie, value, "/auth/", int(oauthLifetime.Seconds()))
	q := url.Values{
		"client_id":     {a.cfg.ClientID},
		"redirect_uri":  {a.redirectURI()},
		"response_type": {"code"},
		"scope":         {"openid email"},
		"hd":            {a.cfg.Domain},
		"state":         {data.State},
		"nonce":         {data.Nonce},
		"prompt":        {"select_account"},
	}
	http.Redirect(w, r, googleAuthURL+"?"+q.Encode(), http.StatusSeeOther)
}

// handleCallback receives the user back from Google.
func (a *Auth) handleCallback(w http.ResponseWriter, r *http.Request) {
	if !a.googleReady() {
		a.fail(w, http.StatusServiceUnavailable, "Inloggningen är inte konfigurerad.", nil)
		return
	}
	var data oauthData
	c, err := r.Cookie(oauthCookie)
	if err == nil {
		err = a.verify(oauthCookie, c.Value, &data)
	}
	state := r.URL.Query().Get("state")
	if err != nil || a.now().Unix() >= data.Expires || !hmac.Equal([]byte(state), []byte(data.State)) {
		a.fail(w, http.StatusBadRequest, "Inloggningen tog för lång tid. Försök igen.", err)
		return
	}
	a.setCookie(w, oauthCookie, "", "/auth/", -1)

	code := r.URL.Query().Get("code")
	if code == "" {
		a.fail(w, http.StatusBadRequest, "Inloggningen avbröts.", nil)
		return
	}
	claims, err := a.exchangeCode(code)
	if err != nil {
		a.fail(w, http.StatusBadGateway, "Google kunde inte bekräfta inloggningen.", err)
		return
	}
	if err := a.checkClaims(claims, data.Nonce); err != nil {
		a.fail(w, http.StatusForbidden, "Bara konton i "+a.cfg.Domain+" får styra timern.", err)
		return
	}
	if err := a.startSession(w, claims.Email); err != nil {
		a.fail(w, http.StatusInternalServerError, "Inloggningen misslyckades.", err)
		return
	}
	http.Redirect(w, r, safeReturnPath(data.Next), http.StatusSeeOther)
}

// exchangeCode trades the authorization code for the claims of the ID token.
//
// The ID token comes directly from Google's token endpoint over TLS, so it is
// accepted without checking its signature (OpenID Connect Core 3.1.3.7).
func (a *Auth) exchangeCode(code string) (*idClaims, error) {
	res, err := a.client.PostForm(a.tokenURL, url.Values{
		"client_id":     {a.cfg.ClientID},
		"client_secret": {a.cfg.ClientSecret},
		"code":          {code},
		"grant_type":    {"authorization_code"},
		"redirect_uri":  {a.redirectURI()},
	})
	if err != nil {
		return nil, err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("token endpoint answered %s", res.Status)
	}
	var body struct {
		IDToken string `json:"id_token"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&body); err != nil {
		return nil, err
	}
	parts := strings.Split(body.IDToken, ".")
	if len(parts) != 3 {
		return nil, errors.New("malformed ID token")
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, err
	}
	var claims idClaims
	if err := json.Unmarshal(payload, &claims); err != nil {
		return nil, err
	}
	return &claims, nil
}

func (a *Auth) checkClaims(c *idClaims, nonce string) error {
	switch {
	case c.Issuer != "https://accounts.google.com" && c.Issuer != "accounts.google.com":
		return errors.New("wrong issuer")
	case c.Audience != a.cfg.ClientID:
		return errors.New("wrong audience")
	case a.now().Unix() >= c.Expires:
		return errors.New("expired ID token")
	case c.Nonce != nonce:
		return errors.New("wrong nonce")
	case !c.EmailVerified:
		return errors.New("unverified e-mail address")
	case strings.ToLower(c.HostedDomain) != a.cfg.Domain || !a.allowedEmail(c.Email):
		return errors.New("account outside the allowed domain")
	}
	return nil
}

// handleMe tells the client whether it may control timers.
func (a *Auth) handleMe(w http.ResponseWriter, r *http.Request) {
	email, _, ok := a.User(r)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"loggedIn": ok, "email": email})
}

// handleLogout ends the session.
func (a *Auth) handleLogout(w http.ResponseWriter, r *http.Request) {
	a.setCookie(w, sessionCookie, "", "/", -1)
	http.Redirect(w, r, safeReturnPath(r.URL.Query().Get("next")), http.StatusSeeOther)
}

func (a *Auth) fail(w http.ResponseWriter, status int, message string, err error) {
	if err != nil {
		a.logger.Printf("Login failed: %v", err)
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	// message only ever contains fixed texts and the configured domain.
	_, _ = fmt.Fprintf(w, "<!doctype html><meta charset=\"utf-8\"><meta name=\"viewport\" content=\"width=device-width\">"+
		"<title>Inloggning</title><body style=\"font-family:sans-serif;padding:2rem\"><p>%s</p><p><a href=\"/\">Till timern</a></p>", message)
}

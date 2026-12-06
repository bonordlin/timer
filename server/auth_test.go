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
	"encoding/base64"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/gorilla/websocket"
)

func testAuth() *Auth {
	return NewAuth(AuthConfig{
		ClientID:     "client",
		ClientSecret: "secret",
		BaseURL:      "https://timer.example.se",
		Domain:       "example.se",
		Secret:       strings.Repeat("k", 32),
	}, log.New(io.Discard, "", 0))
}

func sessionFor(t *testing.T, a *Auth, email string) *http.Cookie {
	t.Helper()
	w := httptest.NewRecorder()
	if err := a.startSession(w, email); err != nil {
		t.Fatal(err)
	}
	return w.Result().Cookies()[0]
}

func userOf(a *Auth, c *http.Cookie) bool {
	r := httptest.NewRequest("GET", "/", nil)
	r.AddCookie(c)
	_, _, ok := a.User(r)
	return ok
}

func TestSessionCookie(t *testing.T) {
	a := testAuth()
	c := sessionFor(t, a, "anna@example.se")
	if !userOf(a, c) {
		t.Fatal("a fresh session should be accepted")
	}
	if !c.HttpOnly || !c.Secure {
		t.Error("the session cookie must be HttpOnly and Secure")
	}
	if userOf(a, sessionFor(t, a, "anna@evil.se")) {
		t.Error("an account outside the domain was accepted")
	}
	if userOf(a, &http.Cookie{Name: sessionCookie, Value: c.Value + "x"}) {
		t.Error("a tampered cookie was accepted")
	}
	other := testAuth()
	other.cfg.Secret = strings.Repeat("z", 32)
	if userOf(other, c) {
		t.Error("a cookie signed with another key was accepted")
	}
	a.now = func() time.Time { return time.Now().Add(sessionLifetime + time.Minute) }
	if userOf(a, c) {
		t.Error("an expired session was accepted")
	}
}

func TestNoSecretMeansNoLogin(t *testing.T) {
	a := testAuth()
	c := sessionFor(t, a, "anna@example.se")
	a.cfg.Secret = ""
	if userOf(a, c) {
		t.Error("a session was accepted without a signing key")
	}
}

func TestDevLoginOnlyOnLocalhost(t *testing.T) {
	a := NewAuth(AuthConfig{BaseURL: "https://timer.example.se", DevLogin: true}, log.New(io.Discard, "", 0))
	if a.cfg.DevLogin {
		t.Error("the development login must be off on a public address")
	}
}

func TestSafeReturnPath(t *testing.T) {
	for in, want := range map[string]string{
		"/": "/", "/salen1/": "/salen1/", "": "/",
		"//evil.se/": "/", "https://evil.se": "/", "/auth/logout": "/",
	} {
		if got := safeReturnPath(in); got != want {
			t.Errorf("safeReturnPath(%q) = %q, want %q", in, got, want)
		}
	}
}

// login runs the whole Google round trip against a fake token endpoint.
func login(t *testing.T, change func(map[string]any)) *http.Response {
	t.Helper()
	a := testAuth()

	start := httptest.NewRecorder()
	a.handleLogin(start, httptest.NewRequest("GET", "/auth/login?next=/salen1/", nil))
	location, err := url.Parse(start.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}

	claims := map[string]any{
		"iss": "https://accounts.google.com", "aud": "client",
		"exp": time.Now().Add(time.Hour).Unix(), "nonce": location.Query().Get("nonce"),
		"email": "anna@example.se", "email_verified": true, "hd": "example.se",
	}
	change(claims)
	google := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := json.Marshal(claims)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"id_token": "h." + base64.RawURLEncoding.EncodeToString(data) + ".s",
		})
	}))
	t.Cleanup(google.Close)
	a.tokenURL = google.URL

	r := httptest.NewRequest("GET", "/auth/google/callback?code=abc&state="+location.Query().Get("state"), nil)
	r.AddCookie(start.Result().Cookies()[0])
	w := httptest.NewRecorder()
	a.handleCallback(w, r)
	return w.Result()
}

func hasSession(res *http.Response) bool {
	for _, c := range res.Cookies() {
		if c.Name == sessionCookie && c.Value != "" {
			return true
		}
	}
	return false
}

func TestGoogleLogin(t *testing.T) {
	res := login(t, func(map[string]any) {})
	if res.StatusCode != http.StatusSeeOther || res.Header.Get("Location") != "/salen1/" || !hasSession(res) {
		t.Fatalf("login failed: %s %q", res.Status, res.Header.Get("Location"))
	}
}

func TestGoogleLoginRefused(t *testing.T) {
	for name, change := range map[string]func(map[string]any){
		"private account": func(c map[string]any) { delete(c, "hd"); c["email"] = "anna@gmail.com" },
		"other domain":    func(c map[string]any) { c["hd"] = "evil.se"; c["email"] = "anna@evil.se" },
		"wrong audience":  func(c map[string]any) { c["aud"] = "someone-else" },
		"wrong nonce":     func(c map[string]any) { c["nonce"] = "x" },
		"unverified":      func(c map[string]any) { c["email_verified"] = false },
		"expired":         func(c map[string]any) { c["exp"] = time.Now().Add(-time.Minute).Unix() },
	} {
		if res := login(t, change); res.StatusCode != http.StatusForbidden || hasSession(res) {
			t.Errorf("%s: expected refusal, got %s", name, res.Status)
		}
	}
}

func TestCallbackNeedsMatchingState(t *testing.T) {
	a := testAuth()
	w := httptest.NewRecorder()
	a.handleCallback(w, httptest.NewRequest("GET", "/auth/google/callback?code=abc&state=forged", nil))
	if w.Code != http.StatusBadRequest {
		t.Errorf("expected 400, got %d", w.Code)
	}
}

type viewer struct {
	t    *testing.T
	conn *websocket.Conn
}

func connect(t *testing.T, server *httptest.Server, path string, header http.Header) *viewer {
	t.Helper()
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+path, header)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return &viewer{t, conn}
}

func (v *viewer) command(cmd string, seconds int64) {
	v.t.Helper()
	data, err := (&CommandMessage{Command: cmd, Seconds: seconds}).MarshalMsg(nil)
	if err != nil {
		v.t.Fatal(err)
	}
	if err := v.conn.WriteMessage(websocket.BinaryMessage, data); err != nil {
		v.t.Fatal(err)
	}
}

// remaining reads messages for a while and returns the last reported time.
func (v *viewer) remaining() int64 {
	v.t.Helper()
	var last int64
	_ = v.conn.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
	for {
		kind, data, err := v.conn.ReadMessage()
		if err != nil {
			return last
		}
		var msg TimerStateMessage
		if kind == websocket.BinaryMessage {
			if _, err := msg.UnmarshalMsg(data); err == nil {
				last = msg.RemainingSeconds
			}
		}
	}
}

func TestOnlyLoggedInUsersControlTheTimer(t *testing.T) {
	a := testAuth()
	logger := log.New(io.Discard, "", 0)
	hub := newHub(logger, "test", "")
	go hub.run()
	server := httptest.NewServer(newHandler(hub, fstest.MapFS{}, a))
	t.Cleanup(server.Close)

	for _, path := range []string{"/ws", "/salen1/ws"} {
		anonymous := connect(t, server, path, nil)
		anonymous.command("set", 600)
		if got := anonymous.remaining(); got != 0 {
			t.Errorf("%s: an anonymous viewer set the timer to %d", path, got)
		}

		cookie := sessionFor(t, a, "anna@example.se")
		controller := connect(t, server, path, http.Header{"Cookie": {cookie.Name + "=" + cookie.Value}})
		screen := connect(t, server, path, nil)
		controller.command("set", 25*60)
		if got := screen.remaining(); got != 25*60 {
			t.Errorf("%s: the screen shows %d, want %d", path, got, 25*60)
		}
	}
}

func TestForeignOriginIsRefused(t *testing.T) {
	hub := newHub(log.New(io.Discard, "", 0), "test", "")
	go hub.run()
	server := httptest.NewServer(newHandler(hub, fstest.MapFS{}, testAuth()))
	t.Cleanup(server.Close)

	_, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/ws",
		http.Header{"Origin": {"https://evil.se"}})
	if err == nil {
		t.Error("a connection from another site was accepted")
	}
}

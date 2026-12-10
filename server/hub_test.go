package server

import (
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// Many clients sending commands at the same time as the ticker sends updates
// used to deadlock the Hub (TimerWatch -> Session -> Hub over unbuffered
// channels). Run with -race to also catch unsynchronized access.
func TestHubUnderLoadDoesNotDeadlock(t *testing.T) {
	hub := newHub(log.New(io.Discard, "", 0), "test", "")
	go hub.run()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.URL.Query().Get("k")
		serveWs(hub, key, time.Now().Add(time.Hour), w, r)
	}))
	defer srv.Close()
	url := "ws" + strings.TrimPrefix(srv.URL, "http")

	commands := []CommandMessage{
		{Command: "set", Seconds: 90}, {Command: "start"}, {Command: "add", Seconds: 5},
		{Command: "toggleblack"}, {Command: "pause"}, {Command: "blackoff"}, {Command: "reset"},
	}
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			key := []string{"a", "b", ""}[i%3]
			conn, _, err := websocket.DefaultDialer.Dial(url+"?k="+key, nil)
			if err != nil {
				t.Error(err)
				return
			}
			defer conn.Close()
			// read everything the hub sends so the client's buffer never fills
			go func() {
				for {
					if _, _, err := conn.ReadMessage(); err != nil {
						return
					}
				}
			}()
			for j := 0; j < 200; j++ {
				b, _ := commands[(i+j)%len(commands)].MarshalMsg(nil)
				if err := conn.WriteMessage(websocket.BinaryMessage, b); err != nil {
					t.Error(err)
					return
				}
				if j%50 == 0 {
					time.Sleep(250 * time.Millisecond) // let the 200 ms ticker run in between
				}
			}
		}(i)
	}

	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("clients did not finish: the hub is stuck")
	}

	// The hub must still answer: a new client gets the welcome message and a state update.
	conn, _, err := websocket.DefaultDialer.Dial(url+"?k=a", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	for i := 0; i < 2; i++ {
		if _, _, err := conn.ReadMessage(); err != nil {
			t.Fatalf("hub did not answer a new client: %v", err)
		}
	}
}

// Viewers who are not logged in may not create sessions beyond MAX_SESSIONS (Gemini 2.4).
func TestAnonymousViewersCannotCreateUnlimitedSessions(t *testing.T) {
	gammal := MAX_SESSIONS
	MAX_SESSIONS = 3
	defer func() { MAX_SESSIONS = gammal }()
	hub := newHub(log.New(io.Discard, "", 0), "test", "")
	go hub.run()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		until := time.Time{}
		if r.URL.Query().Get("inloggad") == "1" {
			until = time.Now().Add(time.Hour)
		}
		serveWs(hub, r.URL.Query().Get("k"), until, w, r)
	}))
	defer srv.Close()
	url := "ws" + strings.TrimPrefix(srv.URL, "http")
	oppen := func(q string) bool {
		conn, _, err := websocket.DefaultDialer.Dial(url+"?"+q, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		_, _, err = conn.ReadMessage() // the welcome message, or a close
		return err == nil
	}
	for _, k := range []string{"nyckel1", "nyckel2", "nyckel3"} {
		if !oppen("k=" + k) {
			t.Fatalf("%s: under the cap a viewer must get a session", k)
		}
	}
	if oppen("k=nyckel4") {
		t.Fatal("a fourth session was created by a viewer who is not logged in")
	}
	if !oppen("k=nyckel1") {
		t.Fatal("an existing session must still accept viewers")
	}
	if !oppen("k=nyckel5&inloggad=1") {
		t.Fatal("a logged-in user must be able to create a session")
	}
}

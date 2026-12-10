// Copyright (C) 2025 Gijs van Tulder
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
	"log"
	"time"

	"github.com/gorilla/websocket"
)

// the key of the timer shown at the root address; not a valid key in a URL,
// so it never collides with a named timer
const mainTimerKey = "_main"

// check for stale sessions every n seconds
const CLEANUP_INTERVAL = 300

// remove stale sessions after at least n seconds since the last client left
const CLEANUP_DELAY = 600

// MAX_SESSIONS caps the number of timers. Anyone may open a viewer for any key, so without a cap a
// script could create sessions (and rows in the state file) without end. A logged-in user may always
// create one.
var MAX_SESSIONS = 300

// A Session represents a timer session with a Timer followed by one or more Clients.
//
// Everything in a Session (the Timer, the clients) is read and written only by
// the Hub goroutine. Earlier versions ran a TimerWatch and a Session goroutine
// per timer, connected by unbuffered channels; a command arriving while a
// one-second update was on its way deadlocked all three, and the Timer fields
// and the clients map were read from other goroutines without locks.
type Session struct {
	key            string               // the key identifying the timer
	timer          *Timer               // the Timer
	clients        map[*Client]struct{} // the clients connected to this timer
	lastDisconnect int64                // the time when the last remaining client disconnected
	lastState      TimerState           // the state last sent to the clients
}

func newSession(h *Hub, key string) *Session {
	session := &Session{
		key:            key,
		timer:          NewTimer(),
		clients:        make(map[*Client]struct{}),
		lastDisconnect: time.Now().Unix(),
	}
	h.sessions[key] = session
	return session
}

// TICK_INTERVAL is how often the Hub looks for timer changes (a running timer changes every second).
const TICK_INTERVAL = 200 * time.Millisecond

// deleteClient removes a client from this session.
func (s *Session) deleteClient(client *Client) {
	delete(s.clients, client)
	if len(s.clients) == 0 {
		s.lastDisconnect = time.Now().Unix()
	}
}

// The Hub manages the list of timer Sessions and the Clients connected to the WebSocket.
type Hub struct {
	logger          *log.Logger                // the server's logger
	persistencePath string                     // the path to the JSON state file, or nil
	commands        chan CommandMessage        // channel for commands sent by the clients
	sessions        map[string]*Session        // set of running sessions mapped by key
	clients         map[*Client]struct{}       // set of connected clients
	register        chan *Client               // channel where new clients are registered
	unregister      chan *Client               // channel where disconnecting clients are unregistered
	cleanup         *time.Ticker               // running a regular cleanup process to remove stale timers
	welcomeMessage  *websocket.PreparedMessage // the welcome message sent to all new clients
}

// newHub creates a new Hub to manage clients and timer sessions.
func newHub(logger *log.Logger, version string, persistencePath string) *Hub {
	welcomeMessage := VersionMessage{Version: version}
	p, err := welcomeMessage.prepareWebsocketMessage()
	if err != nil {
		logger.Fatalf("Error preparing welcome message: %v", err)
	}

	return &Hub{
		logger:          logger,
		persistencePath: persistencePath,
		commands:        make(chan CommandMessage),
		sessions:        make(map[string]*Session),
		register:        make(chan *Client),
		unregister:      make(chan *Client),
		clients:         make(map[*Client]struct{}),
		welcomeMessage:  p,
	}
}

// getSession returns or creates the session for the given key.
func (h *Hub) getSession(key string) *Session {
	session, ok := h.sessions[key]
	if !ok {
		session = newSession(h, key)
		h.sessions[key] = session
	}
	return session
}

// sendUpdate composes a TimerStateMessage and queues it for the clients.
func (h *Hub) sendUpdate(session *Session) {
	s := session.timer.State()
	session.lastState = s
	msg := TimerStateMessage{
		Key:              session.key,
		Active:           s.Active,
		Black:            s.Black,
		Countdown:        s.Countdown,
		Running:          s.Running,
		RemainingSeconds: s.Remaining,
		Clients:          len(session.clients),
	}
	h.sendToClients(msg)
}

// sendToClients sends the TimerStateMessage to the clients observing the timer.
func (h *Hub) sendToClients(msg TimerStateMessage) {
	p, err := msg.prepareWebsocketMessage()
	if err != nil {
		h.logger.Printf("Error preparing message: %v", err)
		return
	}
	session := h.getSession(msg.Key)
	for client := range session.clients {
		select {
		case client.send <- p:
		default:
			h.logger.Printf("Closing connection [%s]: %s\n", client.key, client.conn.RemoteAddr())
			h.getSession(client.key).deleteClient(client)
			delete(h.clients, client)
			close(client.send)
			h.sendUpdate(session)
		}
	}
}

// run starts the Hub. The Hub processes client connections/disconnections and timer events.
func (h *Hub) run() {
	// initialize the persistence loop that writes the state to a JSON file
	persistenceLoop := (*PersistenceLoop)(nil)
	if h.persistencePath != "" {
		// attempt to load the initial state
		state, err := LoadTimerState(h.persistencePath)
		if err != nil {
			h.logger.Printf("Could not restore state from %s: %v", h.persistencePath, err)
		} else {
			h.restore(state)
		}
		persistenceLoop = NewPersistenceLoop(h.logger, h.persistencePath)
		defer persistenceLoop.Close()
	}

	h.cleanup = time.NewTicker(CLEANUP_INTERVAL * time.Second)
	tick := time.NewTicker(TICK_INTERVAL)
	defer tick.Stop()
	for {
		select {
		// handle connecting clients
		case client := <-h.register:
			if _, finns := h.sessions[client.key]; !finns && len(h.sessions) >= MAX_SESSIONS && !time.Now().Before(client.controlUntil) {
				h.logger.Printf("Refusing new session [%s] for %s: %d sessions\n", client.key, client.conn.RemoteAddr(), len(h.sessions))
				close(client.send) // writePump closes the connection
				continue
			}
			h.clients[client] = struct{}{}
			session := h.getSession(client.key)
			session.clients[client] = struct{}{}
			h.logger.Printf("New connection [%s]: %s (client %d)\n", client.key, client.conn.RemoteAddr(), len(session.clients))
			client.send <- h.welcomeMessage
			h.sendUpdate(session)

		// handle disconnecting clients
		case client := <-h.unregister:
			if _, ok := h.clients[client]; ok {
				h.logger.Printf("Closing connection [%s]: %s\n", client.key, client.conn.RemoteAddr())
				session := h.getSession(client.key)
				session.deleteClient(client)
				delete(h.clients, client)
				close(client.send)
				h.sendUpdate(session)
			}

		// send updates for timers whose state changed (a running timer every second)
		case <-tick.C:
			for _, session := range h.sessions {
				if len(session.clients) > 0 && session.timer.State() != session.lastState {
					h.sendUpdate(session)
				}
			}

		// handle commands from clients
		case cmd := <-h.commands:
			session := h.getSession(cmd.Key)
			timer := session.timer
			switch cmd.Command {
			case "start":
				timer.Start()
			case "reset":
				timer.Reset()
			case "pause":
				timer.Pause()
			case "set":
				timer.SetRemaining(cmd.Seconds)
			case "add":
				timer.AddRemaining(cmd.Seconds)
			case "blackon":
				timer.BlackOn()
			case "blackoff":
				timer.BlackOff()
			case "toggleblack":
				timer.ToggleBlack()
			}
			if session.timer.State() != session.lastState {
				h.sendUpdate(session)
			}
			if persistenceLoop != nil {
				persistenceLoop.Save(*h.serialize())
			}

		// periodically remove sessions without active clients
		case <-h.cleanup.C:
			h.logger.Println("Cleaning time!")
			for key, session := range h.sessions {
				h.logger.Printf("Session %s: %d clients", key, len(session.clients))
				if key != mainTimerKey && len(session.clients) == 0 && session.lastDisconnect < time.Now().Unix()-CLEANUP_DELAY {
					h.logger.Println("Closing session " + key)
					delete(h.sessions, key)
				}
			}
		}
	}
}

// serialize serializes the current timer states for JSON export.
func (h *Hub) serialize() *PersistedTimers {
	state := &PersistedTimers{
		Timers: make(map[string]PersistedTimer),
	}
	for key, session := range h.sessions {
		state.Timers[key] = PersistedTimer{
			Black:            session.timer.black,
			Countdown:        session.timer.countdown,
			StartTime:        session.timer.startTime,
			RemainingAtStart: session.timer.remainingAtStart,
		}
	}
	return state
}

// restore restores the timer states from a JSON import.
func (h *Hub) restore(state *PersistedTimers) {
	for key, timerState := range state.Timers {
		session := h.getSession(key)
		session.timer.black = timerState.Black
		session.timer.countdown = timerState.Countdown
		session.timer.startTime = timerState.StartTime
		session.timer.remainingAtStart = timerState.RemainingAtStart
	}
}

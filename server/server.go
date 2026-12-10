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
	"io/fs"
	"log"
	"net/http"
	"time"

	"github.com/gorilla/mux"
)

// addCacheHeaders wraps an http.Handler to add a Cache-Control header to disable caching of the response.
func addCacheHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Add("Cache-Control", "no-cache, no-store, must-revalidate")
		next.ServeHTTP(w, r)
	})
}

// RunServer starts a http.Server to server the application and WebSocket.
func RunServer(addr string, frontend fs.FS, persistencePath string, logger *log.Logger, version string, auth *Auth) {
	hub := newHub(logger, version, persistencePath)
	go hub.run()

	srv := &http.Server{
		Addr:         addr,
		WriteTimeout: time.Second * 15,
		ReadTimeout:  time.Second * 15,
		IdleTimeout:  time.Second * 60,
		Handler:      newHandler(hub, frontend, auth),
	}
	logger.Fatal(srv.ListenAndServe())
}

// addSecurityHeaders keeps the application out of frames on other sites.
func addSecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "same-origin")
		next.ServeHTTP(w, r)
	})
}

// newHandler routes the requests of the application.
func newHandler(hub *Hub, frontend fs.FS, auth *Auth) http.Handler {
	r := mux.NewRouter()

	serveFile := func(name string) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.ServeFileFS(w, r, frontend, name)
		})
	}

	r.StrictSlash(true)
	// websocket connects a viewer; only a logged-in user may also send commands.
	websocket := func(w http.ResponseWriter, r *http.Request, key string) {
		_, expires, ok := auth.User(r)
		if !ok {
			expires = time.Time{}
		}
		serveWs(hub, key, expires, w, r)
	}

	r.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok\n"))
	})
	r.Handle("/auth/login", addCacheHeaders(http.HandlerFunc(auth.handleLogin))).Methods("GET")
	r.Handle("/auth/google/callback", addCacheHeaders(http.HandlerFunc(auth.handleCallback))).Methods("GET")
	r.Handle("/auth/me", addCacheHeaders(http.HandlerFunc(auth.handleMe))).Methods("GET")
	r.Handle("/auth/logout", addCacheHeaders(http.HandlerFunc(auth.handleLogout))).Methods("POST")

	r.Handle("/", addCacheHeaders(serveFile("index.html")))
	r.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		websocket(w, r, mainTimerKey)
	})
	r.PathPrefix("/static/").Handler(addCacheHeaders(http.StripPrefix("/static/", http.FileServerFS(frontend))))
	// Same rule as the client (Router.ts: at least 5 characters), with an upper limit.
	r.Handle("/{key:[-a-zA-Z0-9]{5,40}}/", addCacheHeaders(serveFile("index.html")))
	r.Handle("/{key:[-a-zA-Z0-9]{5,40}}/ws", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		websocket(w, r, mux.Vars(r)["key"])
	}))
	return addSecurityHeaders(r)
}

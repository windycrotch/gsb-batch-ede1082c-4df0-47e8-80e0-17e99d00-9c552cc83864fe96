// BerryMSE: Low-latency live video via Media Source Extensions (MSE)
// Copyright (C) 2020 Chris Hiszpanski
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as
// published by the Free Software Foundation, either version 3 of the
// License, or (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU Affero General Public License for more details.
//
// You should have received a copy of the GNU Affero General Public License
// along with this program.  If not, see <https://www.gnu.org/licenses/>.

package main

import (
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/markbates/pkger"
)

// Command line flag parameters.
var (
	flagListen string
)

func init() {
	flag.StringVar(
		&flagListen, "l", "localhost:2020", "listen on host:port",
	)
}

// newMux wires the websocket endpoint and the static page resources.
// The static file behavior is unchanged for production builds: pkger
// serves the assets embedded by `pkger` into pkged.go. When no embedded
// copy exists (e.g. running `go run` from a checkout), requests fall
// back to the on-disk web/static tree so local runs work from any
// working directory.
func newMux(h *hub) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/websocket", func(w http.ResponseWriter, r *http.Request) {
		serveWs(h, w, r)
	})
	mux.Handle("/", staticFileHandler())
	return mux
}

// staticFileHandler serves page resources, preferring the pkger
// embedded copy and falling back to an on-disk web/static tree. The
// on-disk lookup tries the working directory and the directory holding
// the executable, so a locally built binary runs from anywhere.
func staticFileHandler() http.Handler {
	const root = "/web/static"

	embedded := http.FileServer(pkger.Dir(root))

	var dirs []string
	if cwd, err := os.Getwd(); err == nil {
		dirs = append(dirs, filepath.Join(cwd, "web", "static"))
	}
	if exe, err := os.Executable(); err == nil {
		dirs = append(dirs, filepath.Join(filepath.Dir(exe), "web", "static"))
	}
	var locals []http.Handler
	for _, d := range dirs {
		locals = append(locals, http.FileServer(http.Dir(d)))
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Prefer the embedded assets.
		if f, err := pkger.Open(root + r.URL.Path); err == nil {
			f.Close()
			embedded.ServeHTTP(w, r)
			return
		}
		// No embedded copy: serve from the first on-disk tree that
		// actually contains the requested file. The request path is
		// cleaned by net/http, so simple path joining is safe here.
		rel := filepath.FromSlash(strings.TrimPrefix(r.URL.Path, "/"))
		for i, d := range dirs {
			if _, err := os.Stat(filepath.Join(d, rel)); err == nil {
				locals[i].ServeHTTP(w, r)
				return
			}
		}
		// Nothing found anywhere: let the first local file server
		// produce the standard 404 response.
		if len(locals) > 0 {
			locals[0].ServeHTTP(w, r)
		} else {
			http.NotFound(w, r)
		}
	})
}

func main() {
	flag.Parse()

	// Parse host:port into host and port.
	host, port, err := net.SplitHostPort(flagListen)
	if err != nil {
		log.Fatal(err)
	}

	// One-to-many hub broadcasts NAL units as MP4 fragments to viewers.
	h := newHub(frameWidth, frameHeight)
	go h.run()

	// Frame source: a V4L2 camera on Linux, a synthetic H.264 NAL
	// generator on platforms without /dev/video0 (for local testing).
	src := newSource(h)
	go src.run()

	// Start server.
	fmt.Printf("Listening on http://%v:%v\n", host, port)
	log.Fatal(http.ListenAndServe(flagListen, newMux(h)))
}

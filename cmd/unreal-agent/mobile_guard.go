//go:build linux || darwin

package main

import (
	"fmt"
	"io"
	"net/http"
)

// mobileGuard checks the device token of every request before the bridge routes
// it (8.1). Only /pair is answered without a token.
type mobileGuard struct {
	auth   mobileAuth
	bridge *mobileBridge
	output io.Writer
}

// ServeHTTP answers /pair itself and wraps every other route (8.1). The token
// is checked once, when the request arrives (8.3). An unknown path is checked
// as well, so that a caller without a token cannot learn the routes (8.1).
func (g mobileGuard) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/pair" {
		mobileServePair(w, r, g.auth, g.output)
		return
	}
	_, ok, err := g.auth.mobileAuthenticate(r.Header.Get("Authorization"))
	if err != nil {
		// The reason stays on the output and the token never does (8.2).
		fmt.Fprintf(g.output, "mobile: authenticating the device failed: %v\n", err)
		status, reply := mobileErrorReplyFor(err)
		mobileReply(w, g.output, status, reply)
		return
	}
	if !ok {
		status, reply := mobileErrorReplyFor(mobileFail("unauthorized", nil))
		mobileReply(w, g.output, status, reply)
		return
	}
	g.bridge.ServeHTTP(w, r)
}

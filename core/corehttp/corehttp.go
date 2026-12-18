/*
Package corehttp provides utilities for the webui, gateways, and other
high-level HTTP interfaces to IPFS.
*/
package corehttp

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"time"

	logging "github.com/ipfs/go-log/v2"
	core "github.com/ipfs/kubo/core"
	ma "github.com/multiformats/go-multiaddr"
	manet "github.com/multiformats/go-multiaddr/net"
)

var log = logging.Logger("core/server")

// shutdownTimeout is the timeout after which we'll stop waiting for hung
// commands to return on shutdown.
const shutdownTimeout = 30 * time.Second

// ServeOption registers any HTTP handlers it provides on the given mux.
// It returns the mux to expose to future options, which may be a new mux if it
// is interested in mediating requests to future options, or the same mux
// initially passed in if not.
type ServeOption func(*core.IpfsNode, net.Listener, *http.ServeMux) (*http.ServeMux, error)

// MakeHandler turns a list of ServeOptions into a http.Handler that implements
// all of the given options, in order.
func MakeHandler(n *core.IpfsNode, l net.Listener, options ...ServeOption) (http.Handler, error) {
	topMux := http.NewServeMux()
	mux := topMux
	for _, option := range options {
		var err error
		mux, err = option(n, l, mux)
		if err != nil {
			return nil, err
		}
	}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// ServeMux does not support requests with CONNECT method,
		// so we need to handle them separately
		// https://golang.org/src/net/http/request.go#L111
		if r.Method == http.MethodConnect {
			w.WriteHeader(http.StatusOK)
			return
		}
		topMux.ServeHTTP(w, r)
	})
	return handler, nil
}

// ListenAndServe runs an HTTP server listening at |listeningMultiAddr| with
// the given serve options. The address must be provided in multiaddr format.
//
// TODO intelligently parse address strings in other formats so long as they
// unambiguously map to a valid multiaddr. e.g. for convenience, ":8080" should
// map to "/ip4/0.0.0.0/tcp/8080".
func ListenAndServe(n *core.IpfsNode, listeningMultiAddr string, options ...ServeOption) error {
	addr, err := ma.NewMultiaddr(listeningMultiAddr)
	if err != nil {
		return err
	}

	list, err := manet.Listen(addr)
	if err != nil {
		return err
	}

	// we might have listened to /tcp/0 - let's see what we are listing on
	addr = list.Multiaddr()
	fmt.Printf("RPC API server listening on %s\n", addr)

	return Serve(n, manet.NetListener(list), options...)
}

// Serve accepts incoming HTTP connections on the listener and passes them
// to ServeOption handlers.
func Serve(node *core.IpfsNode, lis net.Listener, options ...ServeOption) error {
	return ServeWithReady(node, lis, nil, options...)
}

// ServeWithReady is like Serve but signals on the ready channel when the
// server is about to accept connections. The channel is closed right before
// server.Serve() is called.
//
// This is useful for callers that need to perform actions (like writing
// address files) only after the server is guaranteed to be accepting
// connections, avoiding race conditions where clients see the file before
// the server is ready.
//
// Passing nil for ready is equivalent to calling Serve().
func ServeWithReady(node *core.IpfsNode, lis net.Listener, ready chan<- struct{}, options ...ServeOption) error {
	return serve(node, lis, ready, nil, options...)
}

// ServeH2CWithReady is like ServeWithReady, and the server also accepts
// cleartext HTTP/2 (h2c, by prior knowledge) next to HTTP/1.1 on the listener.
//
// A client that holds many long-lived responses, such as one "pubsub sub"
// per topic, needs one TCP connection for each of them over HTTP/1.1, and
// runs out of local ports at a few tens of thousands. Over HTTP/2 they share
// connections.
func ServeH2CWithReady(node *core.IpfsNode, lis net.Listener, ready chan<- struct{}, options ...ServeOption) error {
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)
	return serve(node, lis, ready, protocols, options...)
}

const (
	// h2MaxStreams is how many requests one HTTP/2 connection carries at once.
	// It is what net/http allows by default.
	h2MaxStreams = 250
	// h2StreamWindow is how much of a request body a client may send before
	// the handler reads it. It is what net/http allows by default.
	h2StreamWindow = 1 << 20
)

// http2Config gives every request on an HTTP/2 connection a receive window of
// its own, as it has over HTTP/1.1, where it has a connection of its own.
//
// All requests on a connection also share one window, 1 MiB by default, and
// bytes count against it until a handler reads them. One request whose handler
// is not reading can then stop the uploads of all the others. That deadlocks
// when it is waiting for one of them: an "add" waiting for the pin lock behind
// a "repo gc", which waits for an "add" still reading its body. The shared
// window is therefore as large as the windows of all requests together, and is
// never what runs out. It is a limit, not an allocation: memory is used only
// for bytes that arrived and were not read yet.
func http2Config() *http.HTTP2Config {
	return &http.HTTP2Config{
		MaxConcurrentStreams:          h2MaxStreams,
		MaxReceiveBufferPerStream:     h2StreamWindow,
		MaxReceiveBufferPerConnection: h2MaxStreams * h2StreamWindow,
	}
}

// serve runs the server. A nil protocols leaves net/http's default.
func serve(node *core.IpfsNode, lis net.Listener, ready chan<- struct{}, protocols *http.Protocols, options ...ServeOption) error {
	// make sure we close this no matter what.
	defer lis.Close()

	handler, err := MakeHandler(node, lis, options...)
	if err != nil {
		return err
	}

	addr, err := manet.FromNetAddr(lis.Addr())
	if err != nil {
		return err
	}

	select {
	case <-node.Context().Done():
		return fmt.Errorf("failed to start server, process closing")
	default:
	}

	server := &http.Server{
		Handler:   handler,
		Protocols: protocols,
		HTTP2:     http2Config(),
	}

	var serverError error
	serverClosed := make(chan struct{})
	go func() {
		if ready != nil {
			close(ready)
		}
		serverError = server.Serve(lis)
		close(serverClosed)
	}()

	// wait for server to exit.
	select {
	case <-serverClosed:
	// if node being closed before server exits, close server
	case <-node.Context().Done():
		log.Infof("server at %s terminating...", addr)

		go func() {
			ticker := time.NewTicker(5 * time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-ticker.C:
					log.Infof("waiting for server at %s to terminate...", addr)
				case <-serverClosed:
					return
				}
			}
		}()

		// This timeout shouldn't be necessary if all of our commands
		// are obeying their contexts but we should have *some* timeout.
		ctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		err := server.Shutdown(ctx)

		// Should have already closed but we still need to wait for it
		// to set the error.
		<-serverClosed
		serverError = err
	}

	log.Infof("server at %s terminated", addr)
	return serverError
}

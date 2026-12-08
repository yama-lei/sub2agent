// Package netproxy provides each session's egress HTTP proxy.
//
// Claude Code (Bun runtime) only accepts http:// and https:// proxies and fails
// with UnsupportedProxyProtocol on socks5:// (learned from yetone/magpie), so
// the CLI always sees an HTTP proxy; a socks5:// account proxy is the egress
// proxy's upstream.
package netproxy

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
)

func handleConnect(w http.ResponseWriter, r *http.Request, dial func(context.Context, string, string) (net.Conn, error)) {
	dst, err := dial(r.Context(), "tcp", r.Host)
	if err != nil {
		http.Error(w, err.Error(), proxyErrStatus(err))
		return
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		dst.Close()
		http.Error(w, "hijack unsupported", http.StatusInternalServerError)
		return
	}
	clientConn, _, err := hj.Hijack()
	if err != nil {
		dst.Close()
		return
	}
	_, _ = clientConn.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))
	go func() {
		defer dst.Close()
		defer clientConn.Close()
		_, _ = io.Copy(dst, clientConn)
	}()
	go func() {
		defer dst.Close()
		defer clientConn.Close()
		_, _ = io.Copy(clientConn, dst)
	}()
}

func handleHTTP(w http.ResponseWriter, r *http.Request, tr *http.Transport) {
	outReq := r.Clone(r.Context())
	outReq.RequestURI = ""
	resp, err := tr.RoundTrip(outReq)
	if err != nil {
		http.Error(w, err.Error(), proxyErrStatus(err))
		return
	}
	defer resp.Body.Close()
	for k, vs := range resp.Header {
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

func proxyErrStatus(err error) int {
	if errors.Is(err, ErrBlocked) {
		return http.StatusForbidden
	}
	return http.StatusBadGateway
}

// Package install hands out the sub2agent client: the binaries built for
// each platform, their SHA256SUMS, and install scripts (install.sh for
// Linux and macOS, install.ps1 for Windows) that fetch the right binary
// from this server, check it against SHA256SUMS, put it on the PATH and,
// given a key, point the client at this server.
//
//	curl -fsSL https://HOST/install.sh | SUB2AGENT_TOKEN=sub_k_… sh
//	$env:SUB2AGENT_TOKEN='sub_k_…'; irm https://HOST/install.ps1 | iex
//
// The scripts name this server by the address they were fetched from.
package install

import (
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

//go:embed install.sh
var installSh string

//go:embed install.ps1
var installPs1 string

// basePlaceholder is replaced, in each script, by this server's address.
const basePlaceholder = "__SUB2AGENT_BASE__"

// binName is what a client binary is called: sub2agent-OS-ARCH, with
// .exe on Windows.
var binName = regexp.MustCompile(`^sub2agent-(linux|darwin)-(amd64|arm64)$|^sub2agent-windows-(amd64|arm64)\.exe$`)

// Server serves one directory of client binaries.
type Server struct {
	// PublicURL, when set, is the address the scripts name instead of
	// the one each request came in at. See CheckPublicURL.
	PublicURL string

	dir  string
	sums map[string]string // binary name -> sha256 hex
	list []byte            // SHA256SUMS
}

// Open reads dir's client binaries and checksums them. A directory with
// no client binary in it is an error: the install scripts would only fail.
func Open(dir string) (*Server, error) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("client downloads: %w", err)
	}
	d := &Server{dir: dir, sums: map[string]string{}}
	var names []string
	for _, e := range ents {
		if !e.Type().IsRegular() || !binName.MatchString(e.Name()) {
			continue
		}
		sum, err := fileSHA256(filepath.Join(dir, e.Name()))
		if err != nil {
			return nil, fmt.Errorf("client downloads: %w", err)
		}
		d.sums[e.Name()] = sum
		names = append(names, e.Name())
	}
	if len(names) == 0 {
		return nil, fmt.Errorf("client downloads: no sub2agent-OS-ARCH binaries in %s", dir)
	}
	sort.Strings(names)
	var b strings.Builder
	for _, n := range names {
		fmt.Fprintf(&b, "%s  %s\n", d.sums[n], n)
	}
	d.list = []byte(b.String())
	return d, nil
}

// Names lists the binaries served, sorted.
func (d *Server) Names() []string {
	out := make([]string, 0, len(d.sums))
	for n := range d.sums {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// Register adds the download routes to mux.
func (d *Server) Register(mux *http.ServeMux) {
	mux.Handle("GET /install.sh", d)
	mux.Handle("GET /install.ps1", d)
	mux.Handle("GET /download/{name}", d)
}

// ServeHTTP serves /install.sh, /install.ps1, /download/SHA256SUMS and
// /download/sub2agent-OS-ARCH[.exe].
func (d *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	switch p := r.URL.Path; {
	case p == "/install.sh" || p == "/install.ps1":
		base, err := d.PublicURL, error(nil)
		if base == "" {
			base, err = BaseURL(r)
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		script := installSh
		if p == "/install.ps1" {
			script = installPs1
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		_, _ = io.WriteString(w, strings.ReplaceAll(script, basePlaceholder, base))
	case p == "/download/SHA256SUMS":
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		_, _ = w.Write(d.list)
	case strings.HasPrefix(p, "/download/"):
		name := strings.TrimPrefix(p, "/download/")
		if _, ok := d.sums[name]; !ok {
			http.NotFound(w, r)
			return
		}
		f, err := os.Open(filepath.Join(d.dir, name))
		if err != nil {
			http.NotFound(w, r)
			return
		}
		defer f.Close()
		st, err := f.Stat()
		if err != nil {
			http.Error(w, "unreadable", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
		http.ServeContent(w, r, name, st.ModTime(), f)
	default:
		http.NotFound(w, r)
	}
}

// hostRe is a host the install scripts may name: a DNS name or IP and an
// optional port, nothing a shell or PowerShell would read as code.
var hostRe = regexp.MustCompile(`^(?:[A-Za-z0-9](?:[A-Za-z0-9.-]{0,251}[A-Za-z0-9])?|\[[0-9A-Fa-f:.]+\])(?::[0-9]{1,5})?$`)

// CheckPublicURL checks a configured public address: http or https, a
// plain host, no path, query or user. It answers it without a trailing
// slash.
func CheckPublicURL(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || !hostRe.MatchString(u.Host) ||
		u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("public_url %q is not http(s)://host[:port]", raw)
	}
	return u.Scheme + "://" + u.Host, nil
}

// BaseURL is the address the request came in at, scheme and host, as a
// reverse proxy on this machine or in its Docker network reports it.
func BaseURL(r *http.Request) (string, error) {
	scheme, host := "http", r.Host
	if r.TLS != nil {
		scheme = "https"
	}
	if fromLocalProxy(r) {
		if p := firstValue(r.Header.Get("X-Forwarded-Proto")); p == "https" || p == "http" {
			scheme = p
		}
		if h := firstValue(r.Header.Get("X-Forwarded-Host")); h != "" {
			host = h
		}
	}
	if !hostRe.MatchString(host) {
		return "", errors.New("the request names no usable host")
	}
	return scheme + "://" + host, nil
}

func firstValue(v string) string {
	return strings.ToLower(strings.TrimSpace(strings.Split(v, ",")[0]))
}

func fromLocalProxy(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	return ip != nil && (ip.IsLoopback() || ip.IsPrivate())
}

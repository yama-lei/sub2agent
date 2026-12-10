package install

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
)

// buildClient builds the real client for this machine into dir, named as
// the install script asks for it.
func buildClient(t *testing.T, dir string) string {
	t.Helper()
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("install.sh is for Linux and macOS")
	}
	for _, tool := range []string{"sh", "curl"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("no %s", tool)
		}
	}
	name := "sub2agent-" + runtime.GOOS + "-" + runtime.GOARCH
	cmd := exec.Command("go", "build", "-o", filepath.Join(dir, name), "../../cmd/sub2agent")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build client: %v\n%s", err, out)
	}
	return name
}

func runInstall(t *testing.T, base, home string, env ...string) (string, error) {
	t.Helper()
	cmd := exec.Command("sh", "-c", `curl -fsSL "$1/install.sh" | sh`, "sh", base)
	cmd.Env = append([]string{"HOME=" + home, "PATH=" + os.Getenv("PATH")}, env...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// The one-line install fetches the client for this machine, checks it,
// installs sub2agent and sub, and points the client at the server it
// came from with the key given, keeping the user's other settings.
func TestInstallScriptInstallsClientAndPointsItAtServer(t *testing.T) {
	bins := t.TempDir()
	buildClient(t, bins)
	d, err := Open(bins)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	d.Register(mux)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	home := t.TempDir()
	cfgPath := filepath.Join(home, ".config", "sub2agent", "config.toml")
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o700); err != nil {
		t.Fatal(err)
	}
	// an existing config with a setting of the user's own
	if err := os.WriteFile(cfgPath, []byte("token = \"sub_k_old\"\ndefault_agent = \"codex\"\n[policy]\nshell = \"deny\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := runInstall(t, srv.URL, home, "SUB2AGENT_TOKEN=sub_k_newkey", "XDG_CONFIG_HOME="+filepath.Join(home, ".config"))
	if err != nil {
		t.Fatalf("install: %v\n%s", err, out)
	}
	bin := filepath.Join(home, ".local", "bin")
	for _, n := range []string{"sub2agent", "sub"} {
		v, err := exec.Command(filepath.Join(bin, n), "--version").CombinedOutput()
		if err != nil || !strings.Contains(string(v), n) {
			t.Fatalf("%s --version: %v %s", n, err, v)
		}
	}
	var cfg struct {
		Server       string `toml:"server"`
		Token        string `toml:"token"`
		DefaultAgent string `toml:"default_agent"`
		Policy       struct {
			Shell string `toml:"shell"`
		} `toml:"policy"`
	}
	if _, err := toml.DecodeFile(cfgPath, &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.Server != srv.URL || cfg.Token != "sub_k_newkey" || cfg.DefaultAgent != "codex" || cfg.Policy.Shell != "deny" {
		t.Fatalf("config after install = %+v", cfg)
	}
	if st, _ := os.Stat(cfgPath); st.Mode().Perm() != 0o600 {
		t.Fatalf("config mode %v", st.Mode())
	}
	if strings.Contains(out, "sub_k_newkey") {
		t.Fatal("the installer printed the key")
	}
}

// A binary that doesn't match SHA256SUMS is not installed.
func TestInstallScriptRefusesBinaryThatFailsChecksum(t *testing.T) {
	bins := t.TempDir()
	name := buildClient(t, bins)
	d, err := Open(bins)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bins, name), []byte("#!/bin/sh\necho tampered\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(d)
	defer srv.Close()
	home := t.TempDir()
	out, err := runInstall(t, srv.URL, home)
	if err == nil || !strings.Contains(out, "checksum mismatch") {
		t.Fatalf("install of a tampered binary: %v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(home, ".local", "bin", "sub2agent")); !os.IsNotExist(err) {
		t.Fatal("a tampered binary was installed")
	}
}

func get(t *testing.T, h http.Handler, path, remote string, hdr ...string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest("GET", path, nil)
	r.Host = "sub2agent.example.com"
	r.RemoteAddr = remote
	for i := 0; i+1 < len(hdr); i += 2 {
		r.Header.Set(hdr[i], hdr[i+1])
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func fakeBins(t *testing.T) *Server {
	t.Helper()
	dir := t.TempDir()
	for _, n := range []string{"sub2agent-linux-amd64", "sub2agent-windows-arm64.exe", "notes.txt", "sub2agent-plan9-386"} {
		if err := os.WriteFile(filepath.Join(dir, n), []byte(n), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	d, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// Behind Caddy the scripts name the public https address; a forwarded
// host that isn't a plain host name is refused rather than written into
// a script someone pipes into a shell.
func TestInstallScriptNamesTheAddressItWasFetchedFrom(t *testing.T) {
	d := fakeBins(t)
	w := get(t, d, "/install.sh", "127.0.0.1:5000", "X-Forwarded-Proto", "https", "X-Forwarded-Host", "sub2agent.example.com")
	if w.Code != 200 || !strings.Contains(w.Body.String(), `BASE="https://sub2agent.example.com"`) || strings.Contains(w.Body.String(), basePlaceholder) {
		t.Fatalf("install.sh = %d\n%s", w.Code, w.Body)
	}
	w = get(t, d, "/install.ps1", "127.0.0.1:5000", "X-Forwarded-Proto", "https", "X-Forwarded-Host", "sub2agent.example.com")
	if w.Code != 200 || !strings.Contains(w.Body.String(), `$Base = 'https://sub2agent.example.com'`) {
		t.Fatalf("install.ps1 = %d", w.Code)
	}
	// a public peer's forwarded headers are not believed
	w = get(t, d, "/install.sh", "203.0.113.9:5000", "X-Forwarded-Proto", "https", "X-Forwarded-Host", "evil.example")
	if !strings.Contains(w.Body.String(), `BASE="http://sub2agent.example.com"`) {
		t.Fatalf("a public peer's forwarded host was used:\n%s", w.Body)
	}
	for _, bad := range []string{`x$(id)`, "a'b", "a b", `a"b`, "a;b", "a/b"} {
		if w := get(t, d, "/install.sh", "127.0.0.1:5000", "X-Forwarded-Host", bad); w.Code != 400 {
			t.Fatalf("host %q gave %d", bad, w.Code)
		}
	}
}

func TestDownloadsServeOnlyClientBinariesWithSums(t *testing.T) {
	d := fakeBins(t)
	if got := strings.Join(d.Names(), ","); got != "sub2agent-linux-amd64,sub2agent-windows-arm64.exe" {
		t.Fatalf("names = %s", got)
	}
	w := get(t, d, "/download/SHA256SUMS", "127.0.0.1:1")
	if w.Code != 200 || strings.Count(w.Body.String(), "\n") != 2 || !strings.Contains(w.Body.String(), "  sub2agent-linux-amd64\n") {
		t.Fatalf("sums = %d %q", w.Code, w.Body)
	}
	w = get(t, d, "/download/sub2agent-linux-amd64", "127.0.0.1:1")
	if b, _ := io.ReadAll(w.Body); w.Code != 200 || string(b) != "sub2agent-linux-amd64" {
		t.Fatalf("binary = %d %q", w.Code, b)
	}
	for _, p := range []string{"/download/notes.txt", "/download/sub2agent-plan9-386", "/download/..%2fdist.go", "/download/"} {
		if w := get(t, d, p, "127.0.0.1:1"); w.Code != 404 {
			t.Fatalf("%s = %d", p, w.Code)
		}
	}
	if _, err := Open(t.TempDir()); err == nil {
		t.Fatal("an empty client dir opened")
	}
}

func TestPublicURLIsAPlainAddress(t *testing.T) {
	for in, want := range map[string]string{"https://sub2agent.example.com": "https://sub2agent.example.com",
		"http://127.0.0.1:8443/": "http://127.0.0.1:8443"} {
		if got, err := CheckPublicURL(in); err != nil || got != want {
			t.Fatalf("%s = %q %v", in, got, err)
		}
	}
	for _, bad := range []string{"", "ftp://x", "https://a/b", "https://u:p@a", "https://a?x=1", "https://a'b", "wss://a"} {
		if _, err := CheckPublicURL(bad); err == nil {
			t.Fatalf("%q passed", bad)
		}
	}
	d := fakeBins(t)
	d.PublicURL = "https://pub.example.com"
	if w := get(t, d, "/install.sh", "127.0.0.1:1"); !strings.Contains(w.Body.String(), `BASE="https://pub.example.com"`) {
		t.Fatal("public_url not used")
	}
}

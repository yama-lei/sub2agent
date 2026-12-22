package peer

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

var (
	pasteStart = []byte("\x1b[200~")
	pasteEnd   = []byte("\x1b[201~")
	stageExts  = map[string]bool{
		".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".webp": true, ".pdf": true,
	}
)

// maxAttachmentBytes is the largest file or clipboard content sent: the
// server closes a connection that sends a frame over 32 MiB, and base64 adds
// a third.
const maxAttachmentBytes = 20 << 20

// RewriteBracketedPaste checks whether stdin chunk is a bracketed-paste of an
// existing local attachment (image/PDF). If so, it stages the file to the server
// via stageFn and replaces the pasted path with the remote staging path.
func RewriteBracketedPaste(chunk []byte, stageFn func(localPath string) (string, error)) []byte {
	if stageFn == nil || !bytes.Contains(chunk, pasteStart) || !bytes.Contains(chunk, pasteEnd) {
		return chunk
	}
	s := bytes.Index(chunk, pasteStart)
	e := bytes.Index(chunk[s+len(pasteStart):], pasteEnd)
	if e < 0 {
		return chunk
	}
	e += s + len(pasteStart)
	inner := strings.TrimSpace(string(chunk[s+len(pasteStart) : e]))
	candidate := unescapePastedPath(inner)
	ext := strings.ToLower(filepath.Ext(candidate))
	if !stageExts[ext] {
		return chunk
	}
	fi, err := os.Stat(candidate)
	if err != nil || fi.IsDir() || fi.Size() > maxAttachmentBytes {
		return chunk
	}
	remotePath, err := stageFn(candidate)
	if err != nil || remotePath == "" {
		return chunk
	}
	var out bytes.Buffer
	out.Write(chunk[:s+len(pasteStart)])
	out.WriteString(remotePath)
	out.Write(chunk[e:])
	return out.Bytes()
}

func unescapePastedPath(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 && ((s[0] == '\'' && s[len(s)-1] == '\'') || (s[0] == '"' && s[len(s)-1] == '"')) {
		s = s[1 : len(s)-1]
	}
	return strings.ReplaceAll(s, `\ `, " ")
}

// ReadLocalClipboard fetches image/png or text/plain from the local OS clipboard
// without CGo dependencies. Too much content counts as none.
func ReadLocalClipboard(mimeTypes []string) (mime string, data []byte, empty bool) {
	mime, data, empty = readClipboard(mimeTypes)
	if len(data) > maxAttachmentBytes {
		return "", nil, true
	}
	return mime, data, empty
}

func readClipboard(mimeTypes []string) (mime string, data []byte, empty bool) {
	wantImage := false
	for _, m := range mimeTypes {
		if strings.HasPrefix(m, "image/") {
			wantImage = true
			break
		}
	}
	switch runtime.GOOS {
	case "darwin":
		if wantImage {
			tmp := filepath.Join(os.TempDir(), "sub2agent-clip.png")
			_ = os.Remove(tmp)
			script := `set f to POSIX file "` + tmp + `"
try
  set img to the clipboard as «class PNGf»
  set fh to open for access f with write permission
  set eof fh to 0
  write img to fh
  close access fh
end try`
			_ = exec.Command("osascript", "-e", script).Run()
			if b, err := os.ReadFile(tmp); err == nil && len(b) > 0 {
				_ = os.Remove(tmp)
				return "image/png", b, false
			}
		}
		if b, err := exec.Command("pbpaste").Output(); err == nil && len(b) > 0 {
			return "text/plain", b, false
		}
	case "linux":
		if wantImage {
			if p, err := exec.LookPath("wl-paste"); err == nil {
				if b, err := exec.Command(p, "--no-newline", "--type", "image/png").Output(); err == nil && len(b) > 0 {
					return "image/png", b, false
				}
			}
			if p, err := exec.LookPath("xclip"); err == nil {
				if b, err := exec.Command(p, "-selection", "clipboard", "-t", "image/png", "-o").Output(); err == nil && len(b) > 0 {
					return "image/png", b, false
				}
			}
		}
		if p, err := exec.LookPath("wl-paste"); err == nil {
			if b, err := exec.Command(p, "--no-newline").Output(); err == nil && len(b) > 0 {
				return "text/plain", b, false
			}
		}
		if p, err := exec.LookPath("xclip"); err == nil {
			if b, err := exec.Command(p, "-selection", "clipboard", "-o").Output(); err == nil && len(b) > 0 {
				return "text/plain", b, false
			}
		}
	}
	return "", nil, true
}

package shim

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"
)

type editsResponse struct {
	Allow bool `json:"allow"`
}

// RunEditHook is agy's PreToolUse hook for the remote tools that change a
// file. It allows the call when the session is in a mode that accepts edits,
// and has agy ask in every other case, whatever goes wrong: agy takes a hook
// that fails for a yes.
// Args: <callback-file>
func RunEditHook(args []string, in io.Reader, out io.Writer) {
	decision := "ask"
	if len(args) == 1 && plainEdit(in) && editsAccepted(args[0]) {
		decision = "allow"
	}
	_ = json.NewEncoder(out).Encode(map[string]string{"decision": decision})
}

// editsAccepted asks sub2agentd, which knows the session's mode.
func editsAccepted(callbackFile string) bool {
	b, err := os.ReadFile(callbackFile)
	if err != nil {
		return false
	}
	base, ok := strings.CutSuffix(strings.TrimSpace(string(b)), "/mcp")
	if !ok {
		return false
	}
	client := callbackClient(callbackFile)
	client.Timeout = 5 * time.Second
	resp, err := client.Post(base+"/edits", "application/json", nil)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	var res editsResponse
	return resp.StatusCode == http.StatusOK &&
		json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&res) == nil && res.Allow
}

// plainEdit reads agy's description of the call and reports whether the file
// is one an accepted edit may change.
func plainEdit(in io.Reader) bool {
	var call struct {
		ToolCall struct {
			Args struct {
				FilePath string `json:"file_path"`
			} `json:"args"`
		} `json:"toolCall"`
	}
	if json.NewDecoder(io.LimitReader(in, 64<<20)).Decode(&call) != nil {
		return false
	}
	path := call.ToolCall.Args.FilePath
	return path != "" && !runsOrSecret(path)
}

// runsOrSecret reports whether path names a file whose content other
// programs run or that holds secrets. The path is on the user's machine, so
// only its text is known here: what a link leads to is not, and names are
// compared as Windows and macOS would.
func runsOrSecret(path string) bool {
	for _, part := range strings.FieldsFunc(strings.ToLower(path), func(r rune) bool { return r == '/' || r == '\\' }) {
		if part == "." || part == ".." {
			continue
		}
		// "~" is the home directory or a short Windows name, ":" a stream.
		if i := strings.IndexAny(part, "~:"); i >= 0 && !(i == 1 && len(part) == 2 && part[1] == ':') {
			return true
		}
		part = strings.TrimRight(part, ". ")
		if strings.HasPrefix(part, ".env") || strings.HasPrefix(part, ".git") && part != ".gitignore" && part != ".github" ||
			slices.Contains([]string{".vscode", ".idea", ".husky", ".agents", ".claude", ".codex", ".gemini", ".ssh",
				".bashrc", ".bash_profile", ".profile", ".zshrc", ".zprofile", ".npmrc", ".mcp.json"}, part) {
			return true
		}
	}
	return false
}

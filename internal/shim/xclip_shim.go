package shim

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
)

const ClipFileEnv = "SUB2AGENT_CLIP_FILE"

// RunXclip emulates `xclip` / `wl-paste` inside a headless Linux sandbox by
// fetching the user's real local clipboard over the session's loopback bridge.
func RunXclip(args []string) error {
	clipFile := os.Getenv(ClipFileEnv)
	if clipFile == "" {
		return errors.New("xclip-shim: SUB2AGENT_CLIP_FILE not set")
	}
	b, err := os.ReadFile(clipFile)
	if err != nil {
		return fmt.Errorf("xclip-shim: read clip file: %w", err)
	}
	clipURL := strings.TrimSpace(string(b))

	wantTarget := ""
	listTargets := false
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-t", "--type":
			if i+1 < len(args) {
				wantTarget = args[i+1]
				i++
			}
		case "--list-types":
			listTargets = true
		}
	}
	if wantTarget == "TARGETS" {
		listTargets = true
	}

	mimeTypes := []string{"image/png", "text/plain"}
	if wantTarget != "" && wantTarget != "TARGETS" {
		mimeTypes = []string{wantTarget}
	}

	body, _ := json.Marshal(map[string]any{"mime_types": mimeTypes})
	direct := http.DefaultTransport.(*http.Transport).Clone()
	direct.Proxy = nil
	resp, err := (&http.Client{Transport: direct}).Post(clipURL, "application/json", bytes.NewReader(body))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("xclip-shim: status %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	var res struct {
		MimeType string `json:"mime_type"`
		DataB64  string `json:"data_b64"`
		Empty    bool   `json:"empty"`
		Err      string `json:"err"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&res); err != nil {
		return err
	}
	if res.Err != "" {
		return errors.New(res.Err)
	}
	if res.Empty {
		return errors.New("clipboard empty")
	}
	if listTargets {
		if res.MimeType != "" {
			fmt.Fprintln(os.Stdout, res.MimeType)
		}
		return nil
	}
	data, err := base64.StdEncoding.DecodeString(res.DataB64)
	if err != nil {
		return err
	}
	_, err = os.Stdout.Write(data)
	return err
}

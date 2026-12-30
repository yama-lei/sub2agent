package peer

import (
	"testing"

	"github.com/yama-lei/sub2agent/internal/proto"
)

// The portal password never goes over plain ws:// to another host.
func TestPasswordRefusesPlaintextRemoteServer(t *testing.T) {
	for in, want := range map[string]string{
		"wss://gw.example.com":                   "https://gw.example.com/v1/sync",
		"wss://gw.example.com/prefix/v1/session": "https://gw.example.com/prefix/v1/sync",
		"ws://127.0.0.1:8080":                    "http://127.0.0.1:8080/v1/sync",
		"ws://localhost:8080/v1/session":         "http://localhost:8080/v1/sync",
		"ws://gw.example.com":                    "",
		"ws://10.0.0.2:8080":                     "",
	} {
		got, err := secretURL(in, proto.SyncPath)
		if want == "" {
			if err == nil {
				t.Errorf("%s: sent the password to %s", in, got)
			}
			continue
		}
		if err != nil || got != want {
			t.Errorf("%s: %q, %v; want %q", in, got, err, want)
		}
	}
}

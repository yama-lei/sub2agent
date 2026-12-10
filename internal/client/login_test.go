package client

import "testing"

// `sub login` sends the portal password: never over plain ws:// to another host.
func TestLoginRefusesPlaintextRemoteServer(t *testing.T) {
	for in, want := range map[string]string{
		"wss://gw.example.com":                   "https://gw.example.com/v1/transcript-key",
		"wss://gw.example.com/prefix/v1/session": "https://gw.example.com/prefix/v1/transcript-key",
		"ws://127.0.0.1:8080":                    "http://127.0.0.1:8080/v1/transcript-key",
		"ws://localhost:8080/v1/session":         "http://localhost:8080/v1/transcript-key",
		"ws://gw.example.com":                    "",
		"ws://10.0.0.2:8080":                     "",
	} {
		got, err := transcriptKeyURL(in)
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

package proto

import (
	"encoding/json"
	"testing"
)

func TestEnvelopeRoundTrip(t *testing.T) {
	env, err := NewEnvelope(FrameHello, 1, 0, "req-1", HelloPayload{
		Agent: "claude",
		Mode:  ModePTY,
		Cols:  120,
		Rows:  40,
		Cwd:   "/workspace/app",
		OS:    "linux",
		Shell: "bash",
	})
	if err != nil {
		t.Fatalf("NewEnvelope: %v", err)
	}
	raw, err := json.Marshal(env)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var got Envelope
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got.V != Version || got.Type != FrameHello || got.Seq != 1 || got.ID != "req-1" {
		t.Fatalf("unexpected envelope header: %+v", got)
	}
	var hello HelloPayload
	if err := json.Unmarshal(got.Payload, &hello); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	if hello.Agent != "claude" || hello.Mode != ModePTY || hello.Cols != 120 {
		t.Fatalf("unexpected payload: %+v", hello)
	}
}

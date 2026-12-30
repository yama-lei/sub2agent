package workspace

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"
)

func timeline(lines ...string) (out []Event) {
	for i, l := range lines {
		typ, data, _ := strings.Cut(l, " ")
		out = append(out, Event{Seq: uint64(i + 1), Type: typ, Data: json.RawMessage(data)})
	}
	return out
}

func TestFoldMakesAReadableConversation(t *testing.T) {
	events := timeline(
		`user {"text":"hi","source":"user"}`,
		`acp {"sessionUpdate":"agent_thought_chunk","content":{"text":"hmm"}}`,
		`acp {"sessionUpdate":"agent_message_chunk","content":{"text":"Hel"}}`,
		`acp {"sessionUpdate":"agent_message_chunk","content":{"text":"lo"}}`,
		`acp {"sessionUpdate":"tool_call","toolCallId":"a","title":"ls","status":"pending"}`,
		`acp {"sessionUpdate":"tool_call_update","toolCallId":"a","status":"completed"}`,
		`acp {"sessionUpdate":"agent_message_chunk","content":{"text":"Done"}}`,
		`user {"text":"more","source":"via Helper"}`,
		`turn_end {"stop_reason":"error","error":"broke"}`,
	)
	show := func(after uint64) string {
		var b strings.Builder
		for _, m := range fold(events, after) {
			fmt.Fprintf(&b, "%d %s%s: %s\n", m.Seq, m.Role, m.Source, m.Text)
		}
		return b.String()
	}
	want := "1 user: hi\n3 agent: Hello\n5 tool: [completed] ls\n7 agent: Done\n8 uservia Helper: more\n9 note: turn ended: error: broke\n"
	if got := show(0); got != want {
		t.Errorf("got\n%s", got)
	}
	// After the tool began, its end still says which tool it was.
	if got := show(5); !strings.HasPrefix(got, "6 tool: [completed] ls\n7 agent: Done\n") {
		t.Errorf("after 5\n%s", got)
	}
}

func TestPagesLoseNothing(t *testing.T) {
	var lines []string
	for i := 0; i < 100; i++ {
		lines = append(lines, fmt.Sprintf(`user {"text":"%d %s"}`, i, strings.Repeat("x", 2000)))
	}
	events := timeline(lines...)
	latest := page(fold(events, 0), events, 0)
	if !latest.Skipped || latest.Next != 100 || latest.Messages[len(latest.Messages)-1].Seq != 100 {
		t.Fatalf("latest: %+v", latest)
	}
	want, after := uint64(2), uint64(1)
	for more := true; more; {
		r := page(fold(events, after), events, after)
		for _, m := range r.Messages {
			if m.Seq != want {
				t.Fatalf("got message %d, want %d", m.Seq, want)
			}
			want++
		}
		after, more = r.Next, r.More
	}
	if want != 101 || after != 100 {
		t.Fatalf("ended at %d, cursor %d", want, after)
	}
}

func TestClipKeepsWholeCharacters(t *testing.T) {
	s := strings.Repeat("界", 1000)
	got := clip(s, 100)
	if !utf8.ValidString(got) || len(got) > 160 || !strings.Contains(got, "bytes left out") {
		t.Errorf("%q", got)
	}
	if clip("short", 100) != "short" {
		t.Error("a short text changed")
	}
}

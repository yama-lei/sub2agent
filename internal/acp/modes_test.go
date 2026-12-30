package acp

import "testing"

func TestModesFollowWhatTheAgentConfirms(t *testing.T) {
	var m Modes
	accepts := func(when string, want bool) {
		t.Helper()
		if got := m.AllIn([]string{"accept-edits", "auto"}); got != want {
			t.Errorf("%s: %v", when, got)
		}
	}
	c := func(s string) { m.FromClient([]byte(`{"jsonrpc":"2.0",` + s + `}`)) }
	a := func(s string) { m.FromAgent([]byte(`{"jsonrpc":"2.0",` + s + `}`)) }
	accepts("no session", false)
	c(`"id":1,"method":"session/new","params":{}`)
	a(`"id":1,"result":{"sessionId":"s","configOptions":[{"id":"mode","category":"mode","currentValue":"auto"},{"id":"think","currentValue":true}]}`)
	accepts("an option says auto", true)
	c(`"id":2,"method":"session/set_config_option","params":{"sessionId":"s","configId":"mode","value":"default"}`)
	accepts("not confirmed yet", true)
	a(`"id":2,"result":{"configOptions":[{"id":"mode","category":"mode","currentValue":"default"}]}`)
	accepts("an option says default", false)
	c(`"id":"x","method":"session/set_mode","params":{"sessionId":"s","modeId":"accept-edits"}`)
	a(`"id":"x","error":{"code":-1,"message":"no"}`)
	accepts("refused", false)
	c(`"id":"x","method":"session/set_mode","params":{"sessionId":"s","modeId":"accept-edits"}`)
	a(`"id":"x","result":{}`)
	accepts("confirmed", true)
	a(`"method":"session/update","params":{"sessionId":"s","update":{"sessionUpdate":"config_option_update","configOptions":[{"id":"model","category":"model","currentValue":"m"}]}}`)
	accepts("another option changed", true)
	a(`"method":"session/update","params":{"sessionId":"s","update":{"sessionUpdate":"config_option_update","configOptions":[{"id":"mode","category":"mode","currentValue":"plan"}]}}`)
	accepts("the agent left", false)
	a(`"method":"session/update","params":{"sessionId":"s","update":{"sessionUpdate":"current_mode_update","currentModeId":"auto"}}`)
	accepts("the agent came back", true)
	c(`"id":3,"method":"session/new","params":{}`)
	a(`"id":3,"result":{"sessionId":"t"}`)
	accepts("a second session names no mode", false)
	c(`"id":4,"method":"session/close","params":{"sessionId":"t"}`)
	a(`"id":4,"result":{}`)
	accepts("it is closed", true)
	c(`"id":5,"method":"session/new","params":{}`)
	a(`"id":5,"result":{"sessionId":"u","modes":{"currentModeId":"auto"},"configOptions":[{"id":"mode","currentValue":"default"}]}`)
	accepts("two answers that differ", false)
}

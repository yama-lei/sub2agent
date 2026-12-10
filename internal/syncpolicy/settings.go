package syncpolicy

import (
	"regexp"
	"unicode"

	"github.com/yama-lei/sub2agent/internal/proto"
)

// A settingRule accepts a value of the expected shape, returning it in the
// form the server will write (TOML integers arrive as int64, JSON numbers as
// float64), or false to drop the key.
type settingRule func(v any) (any, bool)

var (
	styleRe    = regexp.MustCompile(`^[A-Za-z0-9 _.-]{1,64}$`)
	filenameRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)
)

func matchString(re *regexp.Regexp) settingRule {
	return func(v any) (any, bool) {
		s, ok := v.(string)
		return s, ok && re.MatchString(s)
	}
}

func oneOf(vals ...string) settingRule {
	set := map[string]bool{}
	for _, v := range vals {
		set[v] = true
	}
	return func(v any) (any, bool) {
		s, ok := v.(string)
		return s, ok && set[s]
	}
}

func isModel(v any) (any, bool) {
	s, ok := v.(string)
	return s, ok && proto.ValidModel(s) == nil
}

func isBool(v any) (any, bool) {
	b, ok := v.(bool)
	return b, ok
}

func shortText(v any) (any, bool) {
	s, ok := v.(string)
	if !ok || s == "" || len(s) > 64 {
		return nil, false
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return nil, false
		}
	}
	return s, true
}

func intRange(lo, hi int64) settingRule {
	return func(v any) (any, bool) {
		var n int64
		switch x := v.(type) {
		case int64:
			n = x
		case int:
			n = int64(x)
		case float64:
			if x != float64(int64(x)) {
				return nil, false
			}
			n = int64(x)
		default:
			return nil, false
		}
		return n, n >= lo && n <= hi
	}
}

func filenameList(v any) (any, bool) {
	list, ok := v.([]any)
	if !ok {
		if ss, ok2 := v.([]string); ok2 {
			for _, s := range ss {
				list = append(list, s)
			}
		} else {
			return nil, false
		}
	}
	if len(list) > 8 {
		return nil, false
	}
	out := make([]string, 0, len(list))
	for _, e := range list {
		s, ok := e.(string)
		if !ok || !filenameRe.MatchString(s) {
			return nil, false
		}
		out = append(out, s)
	}
	return out, true
}

// safeSettings lists, per agent, the project settings that only change model
// behaviour. Anything that runs commands (hooks, statusLine, apiKeyHelper,
// MCP servers), sets environment, or changes permissions is absent.
var safeSettings = map[string]map[string]settingRule{
	"claude": {
		"model":                 isModel,
		"effortLevel":           oneOf("low", "medium", "high", "xhigh", "max"),
		"alwaysThinkingEnabled": isBool,
		"outputStyle":           matchString(styleRe),
		"language":              shortText,
	},
	"codex": {
		"model":                          isModel,
		"model_reasoning_effort":         oneOf("none", "minimal", "low", "medium", "high", "xhigh", "max", "ultra"),
		"model_verbosity":                oneOf("low", "medium", "high"),
		"web_search":                     oneOf("disabled", "cached", "live"),
		"project_doc_max_bytes":          intRange(0, MaxFileBytes),
		"project_doc_fallback_filenames": filenameList,
	},
}

// SafeSettingKeys reports whether key is a recognised safe setting for agent
// (used by the client to decide what to collect).
func SafeSettingKeys(agent string) map[string]bool {
	out := map[string]bool{}
	for k := range safeSettings[agent] {
		out[k] = true
	}
	return out
}

// FilterSafeSettings keeps only allowlisted keys whose values have the
// expected shape. It returns nil when nothing survives.
func FilterSafeSettings(agent string, in map[string]any) map[string]any {
	rules := safeSettings[agent]
	if len(rules) == 0 || len(in) == 0 {
		return nil
	}
	out := map[string]any{}
	for k, v := range in {
		rule, ok := rules[k]
		if !ok {
			continue
		}
		if nv, ok := rule(v); ok {
			out[k] = nv
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

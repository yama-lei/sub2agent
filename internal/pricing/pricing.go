// Package pricing prices token usage at the vendors' list prices, from a
// snapshot of models.dev bundled into the binary.
//
// prices.json keeps the anthropic, openai and google models of
// https://models.dev/api.json: per million tokens, input, output,
// cache_read and cache_write, and the first context tier (the prices that
// apply once a request's prompt is over "above" tokens). To refresh it,
// fetch api.json and keep those fields of those three providers.
package pricing

import (
	_ "embed"
	"encoding/json"
	"regexp"
	"strings"
	"sync"
)

//go:embed prices.json
var snapshot []byte

// Rates are the prices of one model, in USD per million tokens.
type Rates struct {
	Input      float64 `json:"input"`
	Output     float64 `json:"output"`
	CacheRead  float64 `json:"cache_read"`
	CacheWrite float64 `json:"cache_write"`
}

type entry struct {
	Rates
	Above int64  `json:"above"`
	Tier  *Rates `json:"tier"`
}

var (
	loadOnce sync.Once
	models   map[string]entry
	// Fetched is when the bundled snapshot was taken.
	Fetched string
)

func load() {
	var s struct {
		Fetched string           `json:"fetched"`
		Models  map[string]entry `json:"models"`
	}
	if err := json.Unmarshal(snapshot, &s); err != nil {
		panic("pricing: bundled prices.json: " + err.Error())
	}
	models, Fetched = s.Models, s.Fetched
}

var (
	dateSuffix   = regexp.MustCompile(`-\d{8}$`)
	effortSuffix = regexp.MustCompile(`-(minimal|low|medium|high|xhigh|max|thinking)$`)
)

// lookup finds the prices of model as a CLI names it: a provider prefix
// ("anthropic/"), a context marker ("[1m]"), a date ("-20251001") or an
// effort ("-medium", as agy names its models) is dropped, and a name the
// snapshot lacks takes the prices of the longest known name it extends.
func lookup(model string) (entry, bool) {
	loadOnce.Do(load)
	m := strings.ToLower(strings.TrimSpace(model))
	if i := strings.LastIndexByte(m, '/'); i >= 0 {
		m = m[i+1:]
	}
	if i := strings.IndexByte(m, '['); i >= 0 {
		m = m[:i]
	}
	for {
		if e, ok := models[m]; ok {
			return e, true
		}
		next := dateSuffix.ReplaceAllString(m, "")
		if next == m {
			next = effortSuffix.ReplaceAllString(m, "")
		}
		if next == m {
			break
		}
		m = next
	}
	best := ""
	for k := range models {
		if len(k) > len(best) && strings.HasPrefix(m, k+"-") {
			best = k
		}
	}
	if best == "" {
		return entry{}, false
	}
	return models[best], true
}

// Known says whether model has a price.
func Known(model string) bool {
	_, ok := lookup(model)
	return ok
}

// Cost is what a request of model costs at list prices. input is the
// uncached input; the prompt is input + cacheRead + cacheWrite, and one
// over the model's context tier is priced at the tier's rates. A model
// with no cache_write price is charged its input price for cache writes.
// An unknown model costs 0 and ok is false.
func Cost(model string, input, output, cacheRead, cacheWrite int64) (usd float64, ok bool) {
	e, ok := lookup(model)
	if !ok {
		return 0, false
	}
	r := e.Rates
	if e.Tier != nil && e.Above > 0 && input+cacheRead+cacheWrite > e.Above {
		r = *e.Tier
	}
	cw := r.CacheWrite
	if cw == 0 {
		cw = r.Input
	}
	usd = (float64(input)*r.Input + float64(output)*r.Output +
		float64(cacheRead)*r.CacheRead + float64(cacheWrite)*cw) / 1e6
	return usd, true
}

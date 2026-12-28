package usage

import (
	"database/sql"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"

	_ "modernc.org/sqlite"
)

// opencodePass reads the messages opencode changed since the last pass from
// its database. A message's tokens grow with each request made for it.
func (m *Meter) opencodePass() []Record {
	path := filepath.Join(m.home, ".local", "share", "opencode", "opencode.db")
	if st, err := os.Lstat(path); err != nil || !st.Mode().IsRegular() {
		return nil
	}
	dsn := url.URL{Scheme: "file", OmitHost: true, Path: path, RawQuery: "_pragma=busy_timeout(1000)&_pragma=query_only(1)"}
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return nil
	}
	defer db.Close()
	// What changed at the time of the last one read may be new, too.
	rows, err := db.Query(`SELECT id, time_updated, data FROM message WHERE time_updated >= ? ORDER BY time_updated`, m.since)
	if err != nil {
		return nil // not set up yet; the next pass reads it all
	}
	defer rows.Close()
	var recs []Record
	for rows.Next() {
		var id string
		var at int64
		var data []byte
		if rows.Scan(&id, &at, &data) != nil {
			return recs
		}
		m.since = max(m.since, at)
		if r, ok := opencodeUsage(data); ok {
			if r = m.grown(id, r); !r.zero() {
				recs = append(recs, r)
			}
		}
	}
	return recs
}

func opencodeUsage(data []byte) (Record, bool) {
	var e struct {
		Role    string `json:"role"`
		ModelID string `json:"modelID"`
		Tokens  struct {
			Input     int64 `json:"input"`
			Output    int64 `json:"output"`
			Reasoning int64 `json:"reasoning"`
			Cache     struct {
				Read  int64 `json:"read"`
				Write int64 `json:"write"`
			} `json:"cache"`
		} `json:"tokens"`
	}
	if json.Unmarshal(data, &e) != nil || e.Role != "assistant" {
		return Record{}, false
	}
	t := e.Tokens
	r := Record{Model: e.ModelID, Input: t.Input, Output: t.Output + t.Reasoning, CacheRead: t.Cache.Read, CacheWrite: t.Cache.Write}
	return r, !r.zero() && min(t.Input, t.Output, t.Reasoning, t.Cache.Read, t.Cache.Write) >= 0
}

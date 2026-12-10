package proto

// `sub sync` (dev-docs/spec.md §7.6): uploading a project's local
// transcripts the archive does not have yet, outside any session.
const (
	TranscriptsPlanPath   = "/v1/transcripts/plan"
	TranscriptsAppendPath = "/v1/transcripts/append"
)

// TranscriptsPlanRequest lists local files; the answer names the ones the
// archive has less of.
type TranscriptsPlanRequest struct {
	Key     string           `json:"key"`
	Agent   string           `json:"agent"`
	Project string           `json:"project"`
	Files   []TranscriptFile `json:"files"`
}

// TranscriptsPlanResponse: Need is what to append to each file, from its
// Offset (the archive's size) on.
type TranscriptsPlanResponse struct {
	Status string           `json:"status"`
	Need   []TranscriptNeed `json:"need,omitempty"`
}

// TranscriptsAppendRequest adds lines to an archived file that is exactly
// Offset bytes long. Only whole lines are kept: the answer's Offset is the
// archive's new size, where the next request starts.
type TranscriptsAppendRequest struct {
	Key       string `json:"key"`
	Agent     string `json:"agent"`
	Project   string `json:"project"`
	SessionID string `json:"session_id"`
	Subpath   string `json:"subpath,omitempty"`
	Offset    int64  `json:"offset"`
	Encoding  string `json:"encoding,omitempty"` // "" or "gzip"
	DataB64   string `json:"data_b64"`
}

// TranscriptsAppendResponse is the archive file's size after the append.
type TranscriptsAppendResponse struct {
	Offset int64 `json:"offset"`
}

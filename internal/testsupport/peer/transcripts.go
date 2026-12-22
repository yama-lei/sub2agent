package peer

import (
	"os"

	"github.com/yama-lei/sub2agent/internal/config"
	"github.com/yama-lei/sub2agent/internal/proto"
	"github.com/yama-lei/sub2agent/internal/testsupport/tools"
)

// manifestSessions bounds how many local sessions a hello lists; the
// server mounts the most recent of them (dev-docs/spec.md §7.3).
const manifestSessions = 500

// transcriptHello tells the server how this machine names things, so it
// can turn sandbox paths into ours, and, with a transcript key, which of
// this project's sessions we have.
func transcriptHello(cfg config.ClientConfig, agent, cwd string) *proto.TranscriptHello {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	th := &proto.TranscriptHello{Home: home, RewriteToolNames: cfg.Transcript.RewriteToolNames}
	if cfg.Transcript.Key != "" && agent == "claude" {
		th.Key = cfg.Transcript.Key
		th.Project = tools.ClaudeProjectKey(cwd)
		th.Files = tools.LocalTranscripts(home, agent, cwd, manifestSessions)
	}
	return th
}

// answerTranscriptNeeds uploads what the welcome asked for before launch.
// It runs after the sync bundle and tools, before the session's other
// traffic. The welcome's later files then go up in the background, chunk
// by chunk between the session's own frames.
func answerTranscriptNeeds(w *proto.TranscriptWelcome, mirror *tools.TranscriptMirror,
	send func(proto.TranscriptUploadPayload) error, notice func(string, ...any)) {
	if w == nil {
		return
	}
	if w.Status == proto.TranscriptsKeyStale {
		notice("transcript key is out of date (password changed?): run `sub login` to sync transcripts again")
	}
	mirror.Gzip = w.Gzip
	for _, need := range w.Need {
		if err := mirror.Upload(need, send); err != nil {
			notice("transcript upload: %v", err)
			return
		}
	}
	if len(w.Later) == 0 {
		return
	}
	go func() {
		for _, need := range w.Later {
			// A dropped connection ends this: the next session asks again.
			if mirror.Upload(need, send) != nil {
				return
			}
		}
	}()
}

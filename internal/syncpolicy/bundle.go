package syncpolicy

import (
	"fmt"
	"path"
	"strings"

	"github.com/yama-lei/sub2agent/internal/proto"
)

// Bundle bounds. The client collects within them; the server drops anything
// beyond them.
const (
	MaxInstructions     = 8
	MaxExtraFiles       = 256
	MaxSkills           = 64
	MaxSkillFilesListed = 30
	MaxGitStatusBytes   = 16 << 10
)

// instructionNames are the project memory files a client may sync, as
// slash paths relative to the project root.
var instructionNames = []string{"CLAUDE.md", "CLAUDE.local.md", ".claude/CLAUDE.md", "AGENTS.md", "AGENTS.override.md", "GEMINI.md"}

// InstructionNames lists the project instruction files to collect, in order.
func InstructionNames() []string { return append([]string(nil), instructionNames...) }

// InstructionAllowed reports whether rel names a known instruction file.
func InstructionAllowed(rel string) bool {
	for _, n := range instructionNames {
		if rel == n {
			return true
		}
	}
	return false
}

// SanitizeBundle applies the sync policy to a bundle received from a client
// and returns a new bundle holding only what may reach the shadow, already
// sanitized, together with a note for every item it dropped. A nil bundle
// stays nil.
func SanitizeBundle(agent string, in *proto.SyncBundlePayload) (*proto.SyncBundlePayload, []string) {
	if in == nil {
		return nil, nil
	}
	var dropped []string
	drop := func(format string, a ...any) { dropped = append(dropped, fmt.Sprintf(format, a...)) }
	out := &proto.SyncBundlePayload{}

	for _, f := range in.Instructions {
		switch {
		case !InstructionAllowed(f.RelPath):
			drop("instruction %q: not a known instruction file", f.RelPath)
		case len(f.Content) > MaxFileBytes:
			drop("instruction %q: larger than %d bytes", f.RelPath, MaxFileBytes)
		case len(out.Instructions) >= MaxInstructions:
			drop("instruction %q: more than %d instruction files", f.RelPath, MaxInstructions)
		default:
			out.Instructions = append(out.Instructions, proto.SyncFile{RelPath: f.RelPath, Content: SanitizeInstructions(f.Content)})
		}
	}

	seen := map[string]bool{}
	for _, f := range in.ExtraFiles {
		rel, ok := ExtraFileAllowed(f.RelPath)
		switch {
		case !ok:
			drop("file %q: not an allowed workflow file", f.RelPath)
		case seen[rel]:
			drop("file %q: duplicate", f.RelPath)
		case len(f.Content) > MaxFileBytes:
			drop("file %q: larger than %d bytes", f.RelPath, MaxFileBytes)
		case len(out.ExtraFiles) >= MaxExtraFiles:
			drop("file %q: more than %d workflow files", f.RelPath, MaxExtraFiles)
		default:
			seen[rel] = true
			out.ExtraFiles = append(out.ExtraFiles, proto.SyncFile{RelPath: rel, Content: SanitizePromptFile(rel, f.Content)})
		}
	}

	for _, sk := range in.Skills {
		dir, ok := SkillDirAllowed(sk.Dir)
		switch {
		case !ok:
			drop("skill %q: not under a skill root", sk.Dir)
		case seen[dir]:
			drop("skill %q: duplicate", sk.Dir)
		case len(sk.SkillMD) > MaxFileBytes:
			drop("skill %q: SKILL.md larger than %d bytes", sk.Dir, MaxFileBytes)
		case len(out.Skills) >= MaxSkills:
			drop("skill %q: more than %d skills", sk.Dir, MaxSkills)
		default:
			seen[dir] = true
			var files []string
			for _, f := range sk.Files {
				if c, ok := cleanRel(f); ok && len(files) < MaxSkillFilesListed {
					files = append(files, c)
				}
			}
			out.Skills = append(out.Skills, proto.SyncSkill{
				Dir:     dir,
				SkillMD: SanitizePromptFile(path.Join(dir, "SKILL.md"), sk.SkillMD),
				Files:   files,
			})
		}
	}

	out.SafeSettings = FilterSafeSettings(agent, in.SafeSettings)
	for k := range in.SafeSettings {
		if _, ok := out.SafeSettings[k]; !ok {
			drop("setting %q: not an allowed %s setting", k, agent)
		}
	}

	gs := in.GitStatus
	if len(gs) > MaxGitStatusBytes {
		gs = gs[:MaxGitStatusBytes]
		drop("git status: truncated to %d bytes", MaxGitStatusBytes)
	}
	out.GitStatus = SanitizeInstructions(strings.ToValidUTF8(gs, ""))
	return out, dropped
}

// Command go answers the questions of the Rust comparison test
// (client/crates/gate/tests/gate/compare) with the Go client's own code: one
// JSON request per line in, one JSON answer per line out. It is built only by
// that test and never shipped.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/yama-lei/sub2agent/internal/config"
	"github.com/yama-lei/sub2agent/internal/proto"
	"github.com/yama-lei/sub2agent/internal/testsupport/tools"
)

type request struct {
	Op string `json:"op"`

	// runtime, mirror, sync
	Root    string   `json:"root"`
	Home    string   `json:"home"`
	Agent   string   `json:"agent"`
	Profile string   `json:"profile"`
	Shell   string   `json:"shell"`
	Deny    []string `json:"deny"`
	Add     []string `json:"add"`
	Gzip    bool     `json:"gzip"`
	Parts   [3]bool  `json:"parts"`

	// call
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
	CancelMs  int             `json:"cancel_ms"`

	// the rest
	A      string                      `json:"a"`
	B      string                      `json:"b"`
	N      int                         `json:"n"`
	Append proto.TranscriptSyncPayload `json:"append"`
	Need   proto.TranscriptNeed        `json:"need"`
}

type post struct {
	Offset int64  `json:"offset"`
	Data   []byte `json:"data"`
}

type push struct {
	Posts    []post  `json:"posts"`
	Progress []int64 `json:"progress"`
	Error    string  `json:"error"`
	Diverged bool    `json:"diverged"`
}

type outcome struct {
	Path     string `json:"path"`
	Error    string `json:"error"`
	Diverged bool   `json:"diverged"`
}

var (
	rt     *tools.Runtime
	mirror *tools.TranscriptMirror
)

func result(path string, err error) outcome {
	if err != nil {
		return outcome{Path: path, Error: err.Error(), Diverged: errors.Is(err, tools.ErrTranscriptDiverged)}
	}
	return outcome{Path: path}
}

func answer(r request) (any, error) {
	switch r.Op {
	case "runtime":
		// The client runs in the workspace.
		if err := os.Chdir(r.Root); err != nil {
			return nil, err
		}
		rt = tools.NewRuntime(r.Root, r.Agent, r.Profile, config.PolicyConfig{
			Shell: r.Shell, DenyPaths: r.Deny, AddDirs: r.Add,
		})
		rt.Home = r.Home
		return rt.ToolDefs(), nil
	case "call":
		ctx := context.Background()
		if r.CancelMs > 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithCancel(ctx)
			defer cancel()
			time.AfterFunc(time.Duration(r.CancelMs)*time.Millisecond, cancel)
		}
		return rt.Execute(ctx, proto.MCPCallPayload{CallID: "1", Name: r.Name, Arguments: r.Arguments}), nil
	case "kill":
		rt.KillBackgroundJobs()
		return nil, nil
	case "inside":
		return tools.InsideDir(r.A, r.B), nil
	case "sensitive":
		return tools.SensitivePath(r.A, r.B), nil
	case "match":
		ok, _ := filepath.Match(r.A, r.B)
		return ok, nil
	case "sanitize":
		return tools.SanitizeToolName(r.A), nil
	case "session_id":
		return proto.ValidSessionID(r.A) == nil, nil
	case "subpath":
		return proto.ValidSubpath(r.A) == nil, nil
	case "project_key":
		return tools.ClaudeProjectKey(r.A), nil
	case "title":
		return tools.TranscriptTitle(r.A, r.N), nil
	case "sync":
		gate := tools.NewRuntime(r.Root, r.Agent, "", config.PolicyConfig{Shell: r.Shell, DenyPaths: r.Deny})
		gate.Home = r.Home
		return tools.CollectProjectSync(r.Root, r.Agent, config.ProjectConfig{
			SyncInstructions: r.Parts[0], SyncSkills: r.Parts[1], SyncSafeSettings: r.Parts[2],
		}, gate.Denied)
	case "local":
		return tools.LocalTranscripts(r.Home, r.Agent, r.Root, r.N), nil
	case "mirror":
		mirror = &tools.TranscriptMirror{Home: r.Home, LocalCwd: r.Root, Agent: r.Agent, Gzip: r.Gzip}
		return nil, nil
	case "append":
		return result(mirror.Append(r.Append)), nil
	case "upload":
		frames := []proto.TranscriptUploadPayload{}
		err := mirror.Upload(r.Need, func(f proto.TranscriptUploadPayload) error {
			frames = append(frames, f)
			return nil
		})
		return map[string]any{"frames": frames, "failed": err != nil}, nil
	case "push":
		p := push{Posts: []post{}, Progress: []int64{}}
		err := mirror.Push(r.Need, func(at int64, data []byte) (int64, error) {
			p.Posts = append(p.Posts, post{at, data})
			switch r.A {
			case "short":
				return at, nil
			case "fail":
				return 0, errors.New("post failed")
			}
			return at + int64(len(data)), nil
		}, func(n int64) { p.Progress = append(p.Progress, n) })
		if err != nil {
			p.Error, p.Diverged = err.Error(), errors.Is(err, tools.ErrPushDiverged)
		}
		return p, nil
	}
	return nil, fmt.Errorf("unknown op %q", r.Op)
}

func run() error {
	in := bufio.NewReader(os.Stdin)
	out := json.NewEncoder(os.Stdout)
	for {
		line, err := in.ReadBytes('\n')
		if err != nil {
			return nil // the test is done
		}
		var r request
		if err := json.Unmarshal(line, &r); err != nil {
			return err
		}
		a, err := answer(r)
		if err != nil {
			return fmt.Errorf("%s: %w", r.Op, err)
		}
		if err := out.Encode(a); err != nil {
			return err
		}
	}
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "compare helper:", err)
		os.Exit(1)
	}
}

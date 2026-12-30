// Command go is the Go half of the sub-wire comparison tests: it runs the
// server's own packages on the input the Rust tests run theirs on. Test
// only: tests/compare builds it into a temporary directory, and no make
// target ships it.
//
// It reads one JSON request per line and answers each with one line.
package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"sort"

	"github.com/yama-lei/sub2agent/internal/config"
	"github.com/yama-lei/sub2agent/internal/crypto"
	"github.com/yama-lei/sub2agent/internal/password"
	"github.com/yama-lei/sub2agent/internal/proto"
	"github.com/yama-lei/sub2agent/internal/syncpolicy"
)

// request holds byte strings as base64, so that any input gets through.
type request struct {
	Op    string            `json:"op"`
	Kind  string            `json:"kind"`
	Data  []byte            `json:"data"`
	Key   []byte            `json:"key"`
	Extra []byte            `json:"extra"`
	Path  string            `json:"path"`
	Out   string            `json:"out"`
	Env   map[string]string `json:"env"`
}

type answer struct {
	Error string   `json:"error,omitempty"`
	Data  []byte   `json:"data"`
	List  []string `json:"list,omitempty"`
	Int   int64    `json:"int"`
}

// The payloads the server and client build from maps, which Go writes with
// sorted keys.
type (
	errorPayload struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	closePayload struct {
		ExitCode *int   `json:"exit_code,omitempty"`
		Reason   string `json:"reason"`
	}
	ptyData struct {
		DataB64 string `json:"data_b64"`
	}
	ptyResize struct {
		Cols uint16 `json:"cols"`
		Rows uint16 `json:"rows"`
	}
	toolsSync struct {
		Tools []proto.MCPToolDef `json:"tools"`
	}
	mcpCancel struct {
		CallID string `json:"call_id"`
	}
	clipReq struct {
		MimeTypes []string `json:"mime_types"`
		ReqID     string   `json:"req_id"`
	}
	clipResp struct {
		DataB64  string `json:"data_b64"`
		Empty    bool   `json:"empty"`
		MimeType string `json:"mime_type"`
		ReqID    string `json:"req_id"`
	}
	fileStage struct {
		DataB64  string `json:"data_b64"`
		Filename string `json:"filename"`
		ReqID    string `json:"req_id"`
	}
	fileStaged struct {
		RemotePath string `json:"remote_path"`
		ReqID      string `json:"req_id"`
	}
)

var types = map[string]func() any{
	"envelope":                          func() any { return new(proto.Envelope) },
	string(proto.FrameHello):            func() any { return new(proto.HelloPayload) },
	string(proto.FrameWelcome):          func() any { return new(proto.WelcomePayload) },
	string(proto.FrameSyncBundle):       func() any { return new(proto.SyncBundlePayload) },
	string(proto.FrameUsage):            func() any { return new(proto.UsagePayload) },
	string(proto.FrameError):            func() any { return new(errorPayload) },
	string(proto.FrameClose):            func() any { return new(closePayload) },
	string(proto.FramePTYIn):            func() any { return new(ptyData) },
	string(proto.FramePTYOut):           func() any { return new(ptyData) },
	string(proto.FramePTYResize):        func() any { return new(ptyResize) },
	string(proto.FrameACPMsg):           func() any { return new(proto.ACPMsgPayload) },
	string(proto.FrameMCPToolsSync):     func() any { return new(toolsSync) },
	string(proto.FrameMCPCall):          func() any { return new(proto.MCPCallPayload) },
	string(proto.FrameMCPResult):        func() any { return new(proto.MCPResultPayload) },
	string(proto.FrameMCPCancel):        func() any { return new(mcpCancel) },
	string(proto.FrameTranscriptSync):   func() any { return new(proto.TranscriptSyncPayload) },
	string(proto.FrameTranscriptUpload): func() any { return new(proto.TranscriptUploadPayload) },
	string(proto.FrameClipReq):          func() any { return new(clipReq) },
	string(proto.FrameClipResp):         func() any { return new(clipResp) },
	string(proto.FrameFileStage):        func() any { return new(fileStage) },
	string(proto.FrameFileStaged):       func() any { return new(fileStaged) },
	string(proto.FrameMachineHello):     func() any { return new(proto.MachineHelloPayload) },
	string(proto.FrameMachineReady):     func() any { return new(proto.MachineReadyPayload) },
	"me":                                func() any { return new(proto.MeResponse) },
	"usage_response":                    func() any { return new(proto.UsageResponse) },
	"quota_response":                    func() any { return new(proto.QuotaResponse) },
	"quota_refresh":                     func() any { return new(proto.QuotaRefreshRequest) },
	"plan_request":                      func() any { return new(proto.TranscriptsPlanRequest) },
	"plan_response":                     func() any { return new(proto.TranscriptsPlanResponse) },
	"append_request":                    func() any { return new(proto.TranscriptsAppendRequest) },
	"append_response":                   func() any { return new(proto.TranscriptsAppendResponse) },
}

func main() {
	in := bufio.NewReader(os.Stdin)
	out := bufio.NewWriter(os.Stdout)
	dec, enc := json.NewDecoder(in), json.NewEncoder(out)
	for {
		var r request
		if err := dec.Decode(&r); err != nil {
			return
		}
		var a answer
		if err := run(r, &a); err != nil {
			a = answer{Error: err.Error()}
		}
		if err := enc.Encode(a); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		out.Flush()
	}
}

func run(r request, a *answer) (err error) {
	text := string(r.Data)
	switch r.Op {
	case "json", "json_nil":
		v := types[r.Kind]()
		if err := json.Unmarshal(r.Data, v); err != nil {
			return err
		}
		if r.Op == "json" {
			fillNil(reflect.ValueOf(v))
		}
		a.Data, err = json.Marshal(v)
	case "validate":
		return map[string]func(string) error{
			"session_id":  proto.ValidSessionID,
			"model":       proto.ValidModel,
			"agent":       proto.ValidAgentName,
			"subpath":     proto.ValidSubpath,
			"client_path": proto.ValidClientPath,
			"keepalive":   config.ValidKeepalive,
		}[r.Kind](text)
	case "keepalive":
		a.Int = int64(config.ClientConfig{Keepalive: text}.KeepaliveInterval())
	case "config":
		for _, k := range []string{"SUB2AGENT_SERVER", "SUB2AGENT_TOKEN"} {
			os.Setenv(k, r.Env[k])
		}
		cfg, err := config.LoadClient(r.Path)
		if err != nil {
			return err
		}
		return config.WriteDefaultClient(r.Out, cfg)
	case "seal", "open", "seal_with", "open_with":
		box, err := crypto.NewBox(r.Key)
		if err != nil {
			return err
		}
		switch r.Op {
		case "seal":
			a.Data, err = box.Seal(r.Data)
		case "open":
			a.Data, err = box.Open(r.Data)
		case "seal_with":
			a.Data, err = box.SealWith(r.Data, r.Extra)
		default:
			a.Data, err = box.OpenWith(r.Data, r.Extra)
		}
		return err
	case "derive":
		a.Data = password.DeriveKey(text, r.Extra)
	case "sanitize":
		switch r.Kind {
		case "imports":
			a.Data = []byte(syncpolicy.NeutralizeImports(text))
		case "instructions":
			a.Data = []byte(syncpolicy.SanitizeInstructions(text))
		default:
			a.Data = []byte(syncpolicy.SanitizePromptFile(r.Kind, text))
		}
	case "path":
		ok := false
		if r.Kind == "skill" {
			_, ok = syncpolicy.SkillDirAllowed(text)
		} else {
			_, ok = syncpolicy.ExtraFileAllowed(text)
		}
		if !ok {
			return errors.New("not allowed")
		}
	case "bundle":
		var b proto.SyncBundlePayload
		if err := json.Unmarshal(r.Data, &b); err != nil {
			return err
		}
		out, dropped := syncpolicy.SanitizeBundle(r.Kind, &b)
		a.Int = int64(len(dropped))
		a.Data, err = json.Marshal(out)
	case "lists":
		a.List = append(a.List, syncpolicy.InstructionNames()...)
		a.List = append(a.List, syncpolicy.ExtraFileDirs()...)
		a.List = append(a.List, syncpolicy.SkillRoots()...)
		for _, agent := range []string{"claude", "codex", "gemini"} {
			var keys []string
			for k := range syncpolicy.SafeSettingKeys(agent) {
				keys = append(keys, agent+"."+k)
			}
			sort.Strings(keys)
			a.List = append(a.List, keys...)
		}
		for _, n := range []int{syncpolicy.MaxFileBytes, syncpolicy.MaxInstructions, syncpolicy.MaxExtraFiles,
			syncpolicy.MaxSkills, syncpolicy.MaxSkillFilesListed, syncpolicy.MaxGitStatusBytes,
			proto.Version, proto.MaxSubpathElems, proto.MaxClientPathLen, proto.UsageMaxDays, proto.UsageDefaultDays} {
			a.List = append(a.List, fmt.Sprint(n))
		}
		a.List = append(a.List, proto.MePath, proto.UsagePath, proto.QuotaPath, proto.QuotaRefreshPath,
			proto.TranscriptsPlanPath, proto.TranscriptsAppendPath)
	default:
		return fmt.Errorf("unknown op %q", r.Op)
	}
	return err
}

// fillNil makes nil lists empty: Go writes null for them and Rust [], a
// difference json_nil shows and this hides from every other case.
func fillNil(v reflect.Value) {
	switch v.Kind() {
	case reflect.Pointer:
		if !v.IsNil() {
			fillNil(v.Elem())
		}
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			fillNil(v.Field(i))
		}
	case reflect.Slice:
		if v.Type().Elem().Kind() == reflect.Uint8 {
			return // raw JSON
		}
		if v.IsNil() {
			v.Set(reflect.MakeSlice(v.Type(), 0, 0))
		}
		for i := 0; i < v.Len(); i++ {
			fillNil(v.Index(i))
		}
	}
}

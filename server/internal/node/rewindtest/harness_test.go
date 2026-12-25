//go:build !windows

package rewindtest_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/compat"
	"github.com/nwverse/persona/server/internal/identity"
	"github.com/nwverse/persona/server/internal/node"
	"github.com/nwverse/persona/server/internal/node/sessionexec"
	"github.com/nwverse/persona/server/internal/noderunner"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

const (
	conversation  = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	claudeVersion = "2.1.353"
	fakeClaudeEnv = "REWINDTEST_FAKE_CLAUDE_HOME"
)

func TestMain(m *testing.M) {
	if home := os.Getenv(fakeClaudeEnv); home != "" {
		os.Exit(fakeClaude(home, os.Args[1:]))
	}
	if len(os.Args) > 1 && os.Args[1] == "runner" {
		if err := noderunner.Command(context.Background(), os.Args[2:], "fixture"); err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	_, legacyHome := compat.EnvNames("PERSONA_HOME")
	for _, k := range []string{"PERSONA_HOME", legacyHome, "PERSONA_AGENT", "PERSONA_ASSISTANT", "HERDR_SOCKET_PATH", "HERDR_SESSION",
		"CLAUDE_CONFIG_DIR", "CODEX_HOME", "ANTHROPIC_BASE_URL", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME", "ZDOTDIR"} {
		_ = os.Unsetenv(k)
	}
	os.Exit(m.Run())
}

func appendLine(path string, v any) {
	raw, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	fh, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		panic(err)
	}
	defer fh.Close()
	_, _ = fh.Write(append(raw, '\n'))
}

func argAfter(argv []string, flag string) string {
	if i := slices.Index(argv, flag); i >= 0 && i+1 < len(argv) {
		return argv[i+1]
	}
	return ""
}

// fakeClaude is `claude -p` with stream-json both ways. It answers each message at once, writing it and a reply to the transcript as
// children of the line it resumed at. With a "hold" file in home, a run without a rewind point leaves its first message running, so
// the ones after it wait, as they do in Claude Code's queue. While it runs, "late" has a line written just before the first cancel is
// answered, which is then too late: that very message ("waiting") or one Claude Code started itself ("other"); and with "deaf" it
// says nothing of a message that arrives and answers no cancel. A run that finds "slow" does not start before it is gone.
func fakeClaude(home string, argv []string) int {
	if slices.Contains(argv, "--version") {
		fmt.Println(claudeVersion + " (Claude Code)")
		return 0
	}
	id := argAfter(argv, "--resume")
	if id == "" {
		id = argAfter(argv, "--session-id")
	}
	if id == "" {
		return 0 // a probe
	}
	appendLine(filepath.Join(home, "starts"), argv)
	for tick := time.NewTicker(10 * time.Millisecond); ; <-tick.C {
		if _, err := os.Stat(filepath.Join(home, "slow")); err != nil {
			break
		}
	}
	path := transcriptPath(home)
	parent := argAfter(argv, "--resume-session-at")
	_, err := os.Stat(filepath.Join(home, "hold"))
	hold := err == nil && parent == ""
	if parent == "" {
		if raw, err := os.ReadFile(path); err == nil {
			for _, line := range strings.Split(string(raw), "\n") {
				var l struct {
					UUID string `json:"uuid"`
				}
				if json.Unmarshal([]byte(line), &l) == nil && l.UUID != "" {
					parent = l.UUID
				}
			}
		}
	}
	out := json.NewEncoder(os.Stdout)
	_ = out.Encode(map[string]any{"type": "system", "subtype": "init", "session_id": id, "claude_code_version": claudeVersion})
	lifecycle := func(uuid, state string) {
		_ = out.Encode(map[string]any{"type": "command_lifecycle", "command_uuid": uuid, "state": state})
	}
	running := ""
	knob := func(name string) string { raw, _ := os.ReadFile(filepath.Join(home, name)); return string(raw) }
	texts := map[string]json.RawMessage{}
	in := bufio.NewScanner(os.Stdin)
	in.Buffer(nil, 16<<20)
	for in.Scan() {
		var m struct {
			Type      string `json:"type"`
			UUID      string `json:"uuid"`
			RequestID string `json:"request_id"`
			Request   struct {
				Subtype string `json:"subtype"`
				Message string `json:"message_uuid"`
			} `json:"request"`
			Message json.RawMessage `json:"message"`
		}
		if json.Unmarshal(in.Bytes(), &m) != nil {
			continue
		}
		switch m.Type {
		case "control_request":
			cancel := m.Request.Subtype == "cancel_async_message"
			if cancel && knob("deaf") != "" {
				continue
			}
			cancelled := cancel && m.Request.Message != running
			if late := knob("late"); cancel && late != "" {
				_ = os.Remove(filepath.Join(home, "late"))
				started := line("user", "auto", parent, "started by itself")
				if late == "waiting" {
					started["uuid"], started["message"], cancelled = m.Request.Message, texts[m.Request.Message], false
				}
				appendLine(path, started)
			}
			_ = out.Encode(map[string]any{"type": "control_response", "response": map[string]any{"subtype": "success", "request_id": m.RequestID,
				"response": map[string]any{"cancelled": cancelled}}})
		case "user":
			texts[m.UUID] = m.Message
			if running != "" && knob("deaf") != "" {
				continue
			}
			lifecycle(m.UUID, "queued")
			if running != "" {
				continue
			}
			lifecycle(m.UUID, "started")
			appendLine(filepath.Join(home, "taken"), string(m.Message))
			appendLine(path, map[string]any{"type": "user", "uuid": m.UUID, "parentUuid": parentOf(parent), "sessionId": id, "version": claudeVersion, "message": m.Message})
			parent = m.UUID
			if hold {
				running = m.UUID
				continue
			}
			appendLine(path, line("assistant", m.UUID+"A", parent, "answered"))
			parent = m.UUID + "A"
			lifecycle(m.UUID, "completed")
			_ = out.Encode(map[string]any{"type": "result", "subtype": "success", "is_error": false, "result": "answered", "session_id": id})
		}
	}
	return 0
}

func parentOf(uuid string) any {
	if uuid == "" {
		return nil
	}
	return uuid
}

func line(role, uuid, parent, text string) map[string]any {
	message := map[string]any{"role": role, "content": []any{map[string]any{"type": "text", "text": text}}}
	if role == "assistant" {
		message["stop_reason"] = "end_turn"
	}
	return map[string]any{"type": role, "uuid": uuid, "parentUuid": parentOf(parent), "sessionId": conversation, "version": claudeVersion, "message": message}
}

func transcriptPath(home string) string {
	return filepath.Join(home, ".claude", "projects", sessionexec.AssistantProjectName(home), conversation+".jsonl")
}

// storedRewind is what the hub's copy of the conversation's state says of its rewind.
type storedRewind struct {
	Anchor string `json:"pending_rewind_anchor"`
	Held   []struct {
		Text string `json:"text"`
	} `json:"rewind_held"`
}

// keptMessage is a message the node gave the manager because the conversation refused it for good.
type keptMessage struct {
	SessionID string `json:"session_id"`
	Message   struct {
		Text        string `json:"text"`
		ClientMsgID string `json:"client_msg_id"`
	} `json:"message"`
	Reason string `json:"reason"`
}

// computer is a home whose node can be started again; the hub's copy of its state lives here.
type computer struct {
	t    *testing.T
	home string

	mu     sync.Mutex
	stored map[string]json.RawMessage
	rows   map[string]proto.Session
	gate   chan struct{} // when set, the hub answers assistant.model once it is closed
	puts   []storedRewind
	kept   []keptMessage // the messages the node said the conversation refused
	deaf   bool          // the manager keeps none of them

	peer *rpc.Peer
	stop func()
}

func newComputer(t *testing.T, lines []any) *computer {
	t.Helper()
	home, err := os.MkdirTemp("", "rw") // short: the runner's sockets live under it
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(home) })
	bin := filepath.Join(home, ".local", "bin")
	cwd := identity.AssistantDir(home)
	for _, dir := range []string{bin, cwd, filepath.Dir(transcriptPath(home))} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	script := fmt.Sprintf("#!/bin/sh\n%s='%s' exec '%s' \"$@\"\n", fakeClaudeEnv, home, os.Args[0])
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, l := range lines {
		appendLine(transcriptPath(home), l)
	}
	t.Setenv("HOME", home)
	t.Setenv("SHELL", "/bin/sh")
	t.Setenv("PATH", bin+":/bin:/usr/bin")
	t.Setenv("PERSONA_SKILLS_DIR", filepath.Join(home, "skills"))
	t.Setenv("PERSONA_PLUGIN_SKILLS_DIR", filepath.Join(home, "plugin-skills"))
	state, _ := json.Marshal(map[string]any{"launcher": "claude", "cwd": cwd, "origin_known": true})
	c := &computer{t: t, home: home, stored: map[string]json.RawMessage{conversation: state}, rows: map[string]proto.Session{}}
	t.Cleanup(func() { c.stop() })
	c.start()
	return c
}

func (c *computer) start() {
	c.t.Helper()
	n, err := node.New("test")
	if err != nil {
		c.t.Fatal(err)
	}
	cNode, cHub := net.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	loaded := make(chan struct{})
	var once sync.Once
	c.peer = rpc.New("hub", cHub)
	c.peer.OnRequest = func(ctx context.Context, method string, params json.RawMessage) (any, error) {
		switch method {
		case "state.load":
			defer once.Do(func() { close(loaded) })
			c.mu.Lock()
			defer c.mu.Unlock()
			sessions := map[string]json.RawMessage{}
			for id, st := range c.stored {
				sessions[id] = st
			}
			return map[string]any{"sessions": sessions}, nil
		case "assistant.model":
			c.mu.Lock()
			gate := c.gate
			c.mu.Unlock()
			if gate != nil {
				select {
				case <-gate:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			return map[string]any{"launcher": "claude", "origin": "user", "origin_known": true, "supervision_role_known": true, "supervision_resolved": true}, nil
		case "assistant.held_refused":
			var q keptMessage
			_ = json.Unmarshal(params, &q)
			c.mu.Lock()
			defer c.mu.Unlock()
			if c.deaf {
				return nil, errors.New("not now")
			}
			c.kept = append(c.kept, q)
			return struct{}{}, nil
		case "assistant.context":
			return map[string]any{"context": ""}, nil
		}
		return map[string]any{"ok": true, "tools": []any{}}, nil
	}
	c.peer.OnEvent = func(method string, params json.RawMessage) {
		var p struct {
			SessionID string          `json:"session_id"`
			State     json.RawMessage `json:"state"`
			Sessions  []proto.Session `json:"sessions"`
		}
		if json.Unmarshal(params, &p) != nil {
			return
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		switch method {
		case "state.put":
			c.stored[p.SessionID] = p.State
			var st storedRewind
			_ = json.Unmarshal(p.State, &st)
			c.puts = append(c.puts, st)
		case "sessions.changed":
			for _, s := range p.Sessions {
				c.rows[s.SessionID] = s
			}
		}
	}
	served, hubDone := make(chan struct{}), make(chan struct{})
	go func() { defer close(served); _ = n.Serve(ctx, cNode, cNode, nil) }()
	go func() { defer close(hubDone); _ = c.peer.Serve(ctx, cHub) }()
	var stopped sync.Once
	c.stop = func() {
		stopped.Do(func() { cancel(); _ = cHub.Close(); _ = cNode.Close(); <-served; <-hubDone })
	}
	c.call("node.configure", map[string]any{"machine_id": "test-box", "manager_id": "assistant", "engines": []string{}}, nil)
	select {
	case <-loaded:
	case <-time.After(10 * time.Second):
		c.t.Fatal("the node did not ask for its state")
	}
}

// restart is the node's next life: the same home and what the hub kept, nothing in memory.
func (c *computer) restart() {
	c.t.Helper()
	c.stop()
	c.start()
}

func (c *computer) try(method string, params, out any) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return c.peer.Call(ctx, method, params, out)
}

func (c *computer) call(method string, params, out any) {
	c.t.Helper()
	if err := c.try(method, params, out); err != nil {
		c.t.Fatalf("%s: %v", method, err)
	}
}

func (c *computer) send(text string) {
	c.t.Helper()
	c.call("assistant.send", map[string]any{"session_id": conversation, "launcher": "claude", "text": text, "origin_known": true}, nil)
}

// sendNamingFile sends a message that names a file in the conversation's directory, and returns the file.
func (c *computer) sendNamingFile() string {
	c.t.Helper()
	dir := identity.AssistantDir(c.home)
	notes := filepath.Join(dir, "notes.txt")
	if err := os.WriteFile(notes, []byte("x"), 0o600); err != nil {
		c.t.Fatal(err)
	}
	named := fmt.Sprintf(`<persona-context kind="file" path="notes.txt" machine="test-box" cwd="%s" launcher="claude" runtime="">notes.txt</persona-context>`, dir) + "\nread the notes"
	c.call("assistant.send", map[string]any{"session_id": conversation, "launcher": "claude", "text": named, "origin_known": true, "client_msg_id": "msg-1", "task_input": true}, nil)
	return notes
}

type rewindAnswer struct {
	Prompt       string `json:"prompt"`
	Anchor       string `json:"anchor_uuid"`
	FirstMessage bool   `json:"first_message"`
}

// rewind goes back to target; confirmed is the boundary of the preview the owner confirmed, "" for a client that sends none.
func (c *computer) rewind(target string, stop bool, confirmed string) (out rewindAnswer, err error) {
	params := map[string]any{"session_id": conversation, "target_item_id": target + "#0", "restore": "conversation", "reason": "rewind"}
	if confirmed != "" {
		params["expected_boundary"] = confirmed
	}
	if stop {
		params["stop"] = true
	}
	err = c.try("session.rewind", params, &out)
	return out, err
}

func (c *computer) preview(target string) (p assistantwire.RewindPreview) {
	c.t.Helper()
	c.call("session.rewind_preview", map[string]any{"session_id": conversation, "target_item_id": target + "#0"}, &p)
	return p
}

// put writes a file the stand-in for Claude Code goes by (fakeClaude).
func (c *computer) put(name, text string) {
	c.t.Helper()
	if err := os.WriteFile(filepath.Join(c.home, name), []byte(text), 0o600); err != nil {
		c.t.Fatal(err)
	}
}

// hold makes the hub keep every assistant.model waiting until the returned func is called.
func (c *computer) hold() (release func()) {
	gate := make(chan struct{})
	c.mu.Lock()
	c.gate = gate
	c.mu.Unlock()
	return sync.OnceFunc(func() {
		c.mu.Lock()
		c.gate = nil
		c.mu.Unlock()
		close(gate)
	})
}

// lines are the transcript lines the conversation shows, without a turn's end mark: whether one shows is not the point here.
func (c *computer) lines() []string {
	c.t.Helper()
	var page struct {
		Items []proto.Item `json:"items"`
	}
	c.call("session.items", map[string]any{"session_id": conversation, "limit": 1000}, &page)
	var out []string
	for _, it := range page.Items {
		if id, _, _ := strings.Cut(it.ID, "#"); !strings.HasSuffix(id, "T") && !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	return out
}

func (c *computer) shows(when string, want ...string) {
	c.t.Helper()
	if got := c.lines(); !slices.Equal(got, want) {
		c.t.Fatalf("%s: shows %v, want %v", when, got, want)
	}
}

func readLines[T any](t *testing.T, path string) (out []T) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		t.Fatal(err)
	}
	for _, l := range strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n") {
		var v T
		if json.Unmarshal([]byte(l), &v) == nil {
			out = append(out, v)
		}
	}
	return out
}

func (c *computer) starts() [][]string {
	return readLines[[]string](c.t, filepath.Join(c.home, "starts"))
}

// taken are the messages the model got, in order.
func (c *computer) taken() []string { return readLines[string](c.t, filepath.Join(c.home, "taken")) }

func (c *computer) row() proto.Session {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.rows[conversation]
}

func (c *computer) until(what string, ok func() bool) {
	c.t.Helper()
	deadline := time.NewTimer(30 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	for !ok() {
		select {
		case <-tick.C:
		case <-deadline.C:
			c.t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// stays watches ok hold for longer than a send takes.
func (c *computer) stays(what string, ok func() bool) {
	c.t.Helper()
	deadline := time.NewTimer(500 * time.Millisecond)
	defer deadline.Stop()
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	for ok() {
		select {
		case <-tick.C:
		case <-deadline.C:
			return
		}
	}
	c.t.Fatalf("did not stay: %s", what)
}

func codeOf(err error) string {
	var re *rpc.Error
	if errors.As(err, &re) {
		return re.Code
	}
	return fmt.Sprint(err)
}

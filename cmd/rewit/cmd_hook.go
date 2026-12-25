package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"time"

	"rewit/internal/dag"
	"rewit/internal/reconcile"
	"rewit/internal/replay"
	"rewit/internal/snapshot"
	"rewit/internal/truth"
)

type hookToolCall struct {
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	Arguments json.RawMessage `json:"arguments"`
	Args      json.RawMessage `json:"args"`
	Output    json.RawMessage `json:"output"`
	Result    json.RawMessage `json:"result"`
	Response  json.RawMessage `json:"response"`
	ExitCode  *int            `json:"exitCode"`
	ExitSnake *int            `json:"exit_code"`
	IsError   bool            `json:"isError"`
	IsErrSnk  bool            `json:"is_error"`
}

type hookPayload struct {
	CWD            string          `json:"cwd"`
	WorkspacePaths []string        `json:"workspacePaths"`
	WorkspaceSnk   []string        `json:"workspace_paths"`
	ConversationID string          `json:"conversationId"`
	ConversationSn string          `json:"conversation_id"`
	SessionID      string          `json:"sessionId"`
	SessionSnk     string          `json:"session_id"`
	StepIdx        *int            `json:"stepIdx"`
	StepIdxSnk     *int            `json:"step_idx"`
	HookEventName  string          `json:"hookEventName"`
	HookEventSnk   string          `json:"hook_event_name"`
	Event          string          `json:"event"`
	ToolCall       *hookToolCall   `json:"toolCall"`
	ToolCallSnk    *hookToolCall   `json:"tool_call"`
	ToolName       string          `json:"toolName"`
	ToolNameSnk    string          `json:"tool_name"`
	ToolUseID      string          `json:"toolUseId"`
	ToolUseIDSnk   string          `json:"tool_use_id"`
	ToolInput      json.RawMessage `json:"toolInput"`
	ToolInputSnk   json.RawMessage `json:"tool_input"`
	ToolOutput     json.RawMessage `json:"toolOutput"`
	ToolOutputSnk  json.RawMessage `json:"tool_output"`
	ToolResp       json.RawMessage `json:"toolResponse"`
	ToolRespSnk    json.RawMessage `json:"tool_response"`
}

type hookResult struct {
	Step   dag.StepNode   `json:"step"`
	ToolIO *replay.ToolIO `json:"tool_io,omitempty"`
}

func runHook(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("hook", flag.ContinueOnError)
	fs.SetOutput(stderr)
	wsFlag := fs.String("C", "", "workspace directory override (defaults to payload cwd/workspacePaths)")
	branch := fs.String("branch", "", "branch name (defaults to active branch)")
	ignoreFlag := fs.String("ignore", "", "comma-separated top-level entries to ignore")
	skipUnchanged := fs.Bool("skip-unchanged", true, "reuse parent snapshot when no files changed")
	keepFlag := fs.Int("keep", 32, "rolling window: keep at most N newest snapshots (0 disables)")
	injectCtx := fs.Bool("inject-context", false, "emit Antigravity hook JSON (injectSteps on SessionStart, {} otherwise)")
	ingestSock := fs.String("ingest-socket", "", "optional AF_UNIX hook ingest socket (rewit watch -hook-socket)")
	quiet := fs.Bool("quiet", false, "suppress stdout output")
	jsonOut := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}

	raw, err := io.ReadAll(stdin)
	if err != nil {
		return fmt.Errorf("rewit hook: read stdin: %w", err)
	}
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return nil
	}

	var p hookPayload
	if err := json.Unmarshal(raw, &p); err != nil {
		return fmt.Errorf("rewit hook: parse payload: %w", err)
	}

	ws := *wsFlag
	if ws == "" {
		ws = firstNonEmpty(p.CWD, firstElem(p.WorkspacePaths), firstElem(p.WorkspaceSnk))
		if ws == "" {
			return nil
		}
		info, statErr := os.Stat(ws)
		if statErr != nil || !info.IsDir() {
			return nil
		}
	}

	convID := firstNonEmpty(p.ConversationID, p.ConversationSn)
	sessionID := firstNonEmpty(p.SessionID, p.SessionSnk)
	agentStepIdx := p.StepIdx
	if agentStepIdx == nil {
		agentStepIdx = p.StepIdxSnk
	}
	eventName := firstNonEmpty(p.HookEventName, p.HookEventSnk, p.Event, "hook")

	tc := p.ToolCall
	if tc == nil {
		tc = p.ToolCallSnk
	}
	var toolID, toolName, toolInput, toolOutput string
	var exitCode int
	if tc != nil {
		toolID = tc.ID
		toolName = tc.Name
		toolInput = firstRawString(tc.Input, tc.Arguments, tc.Args)
		toolOutput = firstRawString(tc.Output, tc.Result, tc.Response)
		if tc.ExitCode != nil {
			exitCode = *tc.ExitCode
		} else if tc.ExitSnake != nil {
			exitCode = *tc.ExitSnake
		} else if tc.IsError || tc.IsErrSnk {
			exitCode = 1
		}
	}
	if toolName == "" {
		toolName = firstNonEmpty(p.ToolName, p.ToolNameSnk)
	}
	if toolID == "" {
		toolID = firstNonEmpty(p.ToolUseID, p.ToolUseIDSnk)
	}
	if toolInput == "" {
		toolInput = firstRawString(p.ToolInput, p.ToolInputSnk)
	}
	if toolOutput == "" {
		toolOutput = firstRawString(p.ToolOutput, p.ToolOutputSnk, p.ToolResp, p.ToolRespSnk)
	}

	toolName, toolInput, toolOutput = normalizeHookTool(toolName, toolInput, toolOutput)

	if sock := strings.TrimSpace(*ingestSock); sock != "" {
		if conn, derr := net.DialTimeout("unix", sock, time.Second); derr == nil {
			evID := firstNonEmpty(toolID, fmt.Sprintf("%s:%d", convID, time.Now().UnixNano()))
			_ = json.NewEncoder(conn).Encode(reconcile.IngestEvent{
				EventID:   evID,
				Scope:     ws,
				StreamID:  firstNonEmpty(convID, sessionID, "default"),
				Branch:    *branch,
				Payload:   eventName + ":" + toolName,
				Metadata:  map[string]any{"event": eventName, "tool": toolName, "exit": exitCode},
				Timestamp: time.Now().UTC(),
			})
			_ = conn.Close()
		}
	}

	note := eventName
	if toolName != "" {
		note = eventName + ":" + toolName
	}

	snapStore, err := snapshot.NewStore(ws)
	if err != nil {
		return err
	}
	dagStore, err := dag.NewFileStore(ws)
	if err != nil {
		return err
	}
	snapOpts := parseOptions(*ignoreFlag)
	snapOpts.ParentID = headSnapshotID(dagStore, *branch)
	snapOpts.SkipIfUnchanged = *skipUnchanged
	snapInfo, err := snapStore.Create("", snapOpts)
	if err != nil {
		return err
	}
	if *keepFlag > 0 && snapInfo.ID != snapOpts.ParentID {
		if _, err := snapStore.PruneKeep(*keepFlag, false); err != nil {
			return err
		}
	}
	verified := toolName != "" && exitCode == 0 && isVerificationCommand(toolName, toolInput)
	verifiedBy := ""
	if verified {
		verifiedBy = toolName
	}
	node, err := dagStore.AppendNode(dag.StepNode{
		Branch:         *branch,
		SnapshotID:     snapInfo.ID,
		GitRef:         snapInfo.GitRef,
		ConversationID: convID,
		SessionID:      sessionID,
		TraceID:        toolID,
		AgentStepIdx:   agentStepIdx,
		Note:           note,
		Verified:       verified,
		VerifiedBy:     verifiedBy,
	})
	if err != nil {
		return err
	}

	var recorded *replay.ToolIO
	if toolName != "" {
		replayStore, err := replay.NewFileStore(ws)
		if err != nil {
			return err
		}
		rec, err := replayStore.Record(replay.ToolIO{
			StepID:   node.ID,
			ToolName: toolName,
			Input:    toolInput,
			Output:   toolOutput,
			ExitCode: exitCode,
		})
		if err != nil {
			return err
		}
		recorded = &rec
	}

	if *injectCtx {
		if strings.EqualFold(eventName, "SessionStart") {
			if msg := buildSessionStartContext(ws, dagStore); msg != "" {
				return json.NewEncoder(stdout).Encode(map[string]any{
					"injectSteps": []map[string]any{
						{
							"systemMessage": map[string]any{
								"systemMessage": msg,
							},
						},
					},
				})
			}
		}
		fmt.Fprintln(stdout, "{}")
		return nil
	}
	if *quiet {
		return nil
	}
	if *jsonOut {
		return json.NewEncoder(stdout).Encode(hookResult{Step: node, ToolIO: recorded})
	}
	if recorded != nil {
		fmt.Fprintf(stdout, "%s\tbranch=%s\tsnapshot=%s\ttool_io=%s\n", node.ID, node.Branch, node.SnapshotID, recorded.ID)
	} else {
		fmt.Fprintf(stdout, "%s\tbranch=%s\tsnapshot=%s\n", node.ID, node.Branch, node.SnapshotID)
	}
	return nil
}

// buildSessionStartContext renders a concise intra-commit brief (status, active
// user decisions, and pinned cross-commit lessons) for SessionStart injection.
func buildSessionStartContext(ws string, dagStore *dag.FileStore) string {
	st := dagStore.Status()
	decisions := dagStore.Decisions(st.ActiveBranch)

	var pinned []truth.Claim
	if truthStore, err := truth.NewFileStore(ws); err == nil {
		pinned = truthStore.PinnedClaims()
	}

	// Only inject when there is meaningful prior state beyond the brand-new SessionStart step.
	if st.StepsSinceCheckpoint <= 1 && len(decisions) == 0 && len(pinned) == 0 {
		return ""
	}

	var b strings.Builder
	fmt.Fprintf(&b, "[rewit context] branch=%s", st.ActiveBranch)
	if st.HeadSeq > 0 {
		fmt.Fprintf(&b, " step=#%d", st.HeadSeq)
	}
	if st.HeadAgentStepIdx != nil {
		fmt.Fprintf(&b, " agent_step=%d", *st.HeadAgentStepIdx)
	}
	fmt.Fprintf(&b, " steps_since_checkpoint=%d", st.StepsSinceCheckpoint)
	if st.LastGreenID != "" {
		if st.LastGreenSeq > 0 {
			fmt.Fprintf(&b, " last_green=%s(#%d)", st.LastGreenID, st.LastGreenSeq)
		} else {
			fmt.Fprintf(&b, " last_green=%s", st.LastGreenID)
		}
	}
	b.WriteByte('\n')

	if len(decisions) > 0 {
		b.WriteString("Active User Decisions:\n")
		limit := len(decisions)
		start := 0
		if limit > 5 {
			start = limit - 5
		}
		for _, rec := range decisions[start:] {
			fmt.Fprintf(&b, "- [%s] %s", rec.Decision.Scope, rec.Decision.Choice)
			if rec.Decision.Intent != "" {
				fmt.Fprintf(&b, " [intent: %s]", rec.Decision.Intent)
			}
			if rec.Decision.Rationale != "" {
				fmt.Fprintf(&b, " (%s)", rec.Decision.Rationale)
			}
			b.WriteByte('\n')
		}
	}

	if len(pinned) > 0 {
		b.WriteString("Pinned Cross-Commit Lessons:\n")
		limit := len(pinned)
		start := 0
		if limit > 8 {
			start = limit - 8
		}
		for _, c := range pinned[start:] {
			fmt.Fprintf(&b, "- %s", c.Summary)
			if len(c.Tags) > 0 {
				fmt.Fprintf(&b, " [%s]", strings.Join(c.Tags, ", "))
			}
			b.WriteByte('\n')
		}
	}
	return strings.TrimSpace(b.String())
}

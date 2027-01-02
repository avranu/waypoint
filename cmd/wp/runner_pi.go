package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"git.jmann.me/claude/waypoint/internal/core"
	"git.jmann.me/claude/waypoint/internal/harness"
)

// piStatusModels probes `pi --list-models` to report configured models and
// readiness to the Waypoint runner server.
func piStatusModels(ctx context.Context, bin string) (signedIn *bool, detail string, models []core.RunnerModel) {
	out, code := cliProbe(ctx, bin, "--list-models")
	if code == probeKilled {
		return nil, probeUnfinished, nil
	}
	if code != 0 {
		return boolp(false), statusLine(out), nil
	}
	seen := map[string]bool{}
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		prov, mod := strings.TrimSpace(fields[0]), strings.TrimSpace(fields[1])
		if strings.EqualFold(prov, "provider") && strings.EqualFold(mod, "model") {
			continue
		}
		if strings.EqualFold(prov, "No") || strings.HasPrefix(prov, "/") {
			continue
		}
		id := prov + "/" + mod
		if seen[id] {
			continue
		}
		seen[id] = true
		models = append(models, core.RunnerModel{
			ID:    id,
			Label: id,
		})
	}
	if len(models) == 0 {
		return boolp(false), "no models configured (configure ~/.pi/agent/models.json or run pi auth login)", nil
	}
	return boolp(true), fmt.Sprintf("%d models configured", len(models)), models
}

// piDriver executes a Waypoint runner job via `pi -p --mode json`.
func piDriver(in agentJob, prompt, work string) (*cliDriver, error) {
	_ = work
	fullPrompt := askForJSON(prompt, in.JSONSchema)

	args := []string{"-p", "--mode", "json"}
	if in.Model != "" {
		args = append(args, "--model", in.Model)
	}
	if eff := strings.TrimSpace(in.Effort); eff != "" {
		args = append(args, "--thinking", eff)
	}
	env := map[string]string{
		"PI_CODING_AGENT": "1",
		"PI_HARNESS":      "1",
	}
	if in.NoTools {
		args = append(args, "--no-tools")
		env[runnerReadOnlyEnv] = "1"
		env[runnerNoBashEnv] = "1"
	} else if in.ReadOnly {
		args = append(args, "--tools", "read,grep,find,ls")
		env[runnerReadOnlyEnv] = "1"
		env[runnerNoBashEnv] = "1"
	}
	args = append(args, "--", fullPrompt)

	var answer string
	var tokens tokenUse
	var failure string
	d := &cliDriver{
		args:     args,
		keepKeys: true,
		env:      env,
		isStream: true,
		calls:    &callClock{},
	}

	d.line = func(line []byte, out *logSink) {
		var ev struct {
			Type       string          `json:"type"`
			ID         string          `json:"id"`
			ToolCallID string          `json:"toolCallId"`
			ToolName   string          `json:"toolName"`
			Args       json.RawMessage `json:"args"`
			IsError    bool            `json:"isError"`
			FinalError string          `json:"finalError"`
			Message    *struct {
				Role         string `json:"role"`
				StopReason   string `json:"stopReason"`
				ErrorMessage string `json:"errorMessage"`
				Content      []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"content"`
				Usage *struct {
					Input        int64 `json:"input"`
					Output       int64 `json:"output"`
					CacheRead    int64 `json:"cacheRead"`
					CacheWrite   int64 `json:"cacheWrite"`
					CacheWrite1h int64 `json:"cacheWrite1h"`
					Cost         struct {
						Total float64 `json:"total"`
					} `json:"cost"`
				} `json:"usage"`
			} `json:"message"`
		}
		if json.Unmarshal(line, &ev) != nil {
			return
		}
		switch ev.Type {
		case "session":
			if ev.ID != "" {
				d.sessionID = ev.ID
			}
		case "tool_execution_start":
			if ev.ToolCallID != "" {
				normName, normArgs := harness.NormalizeTool("pi", ev.ToolName, ev.Args)
				var inMap map[string]any
				_ = json.Unmarshal(normArgs, &inMap)
				d.calls.beginTool(ev.ToolCallID, normName, inMap, hint(inMap))
				if normName == harness.ToolBash {
					if cmd, ok := inMap["command"].(string); ok && cmd != "" {
						fmt.Fprintf(out, "$ %s\n", strings.Join(strings.Fields(cmd), " "))
					}
				}
			}
		case "tool_execution_end":
			if ev.ToolCallID != "" {
				d.calls.endResult(ev.ToolCallID, callResultSig(ev.IsError, ""))
			}
		case "message_end":
			if ev.Message == nil || ev.Message.Role != "assistant" {
				return
			}
			var parts []string
			for _, c := range ev.Message.Content {
				if c.Type == "text" && strings.TrimSpace(c.Text) != "" {
					parts = append(parts, c.Text)
				}
			}
			if len(parts) > 0 {
				answer = strings.Join(parts, "\n")
				fmt.Fprintf(out, "%s\n", strings.TrimSpace(answer))
			}
			if ev.Message.StopReason == "error" && ev.Message.ErrorMessage != "" {
				failure = ev.Message.ErrorMessage
				fmt.Fprintf(out, "error: %s\n", failure)
			}
			if u := ev.Message.Usage; u != nil {
				cw5 := u.CacheWrite - u.CacheWrite1h
				if cw5 < 0 {
					cw5 = 0
				}
				// Note: Pi's usage.output already includes reasoning tokens.
				tokens.add(tokenUse{
					Input:        u.Input,
					Output:       u.Output,
					CacheRead:    u.CacheRead,
					CacheWrite:   u.CacheWrite,
					CacheWrite5m: cw5,
					CacheWrite1h: u.CacheWrite1h,
					CostUSD:      u.Cost.Total,
				})
			}
		case "auto_retry_end":
			if ev.FinalError != "" {
				failure = ev.FinalError
			}
		}
	}

	d.finish = func([]byte) (string, json.RawMessage, tokenUse, error) {
		emptyAnswer := strings.TrimSpace(answer) == ""
		if failure != "" && emptyAnswer {
			return "", nil, tokens, cliErrf("pi reported an error: %s", excerpt(failure, 300))
		}
		var structured json.RawMessage
		if in.JSONSchema != "" && !emptyAnswer {
			raw := strings.TrimSpace(answer)
			if m := fenceRE.FindStringSubmatch(raw); len(m) == 2 {
				raw = strings.TrimSpace(m[1])
			}
			if json.Valid([]byte(raw)) {
				structured = json.RawMessage(raw)
			}
		}
		return answer, structured, tokens, nil
	}
	return d, nil
}

package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
)

const (
	hookOutputFormatAntigravity = "antigravity"
	hookOutputFormatCodex       = "codex"
	hookOutputFormatGemini      = "gemini"
)

func writeProviderHookContextForEvent(stdout io.Writer, format, eventName, content string) error {
	if content == "" {
		return nil
	}
	switch strings.ToLower(strings.TrimSpace(format)) {
	case hookOutputFormatAntigravity:
		return json.NewEncoder(stdout).Encode(antigravityHookAdditionalContext(content))
	case hookOutputFormatCodex:
		return json.NewEncoder(stdout).Encode(codexHookOutput(eventName, content))
	case hookOutputFormatGemini:
		return json.NewEncoder(stdout).Encode(geminiHookAdditionalContext(content))
	}
	_, err := io.WriteString(stdout, content)
	return err
}

// writeHookTimeoutNotice says in one line that the hook command args ran out of
// time and that its output was dropped. A hook that fails open exits 0, and
// without the line the model takes it for a hook that had nothing to say.
//
// The line goes out in the format the command itself was asked for. payload is
// what the provider sent the hook; the event it names gets no line in two cases.
// Cursor's beforeSubmitPrompt takes only JSON, with no field that reaches the
// model. On Stop, a Codex hook speaks by refusing the stop (codexHookOutput), so
// a slow store would keep the session from ending.
func writeHookTimeoutNotice(stdout io.Writer, args []string, timeout time.Duration, payload []byte) error {
	event := hookEventName(payload)
	switch event {
	case "beforeSubmitPrompt", "Stop":
		return nil
	case "":
		event = "UserPromptSubmit"
	}
	command := strings.Join(strings.Fields(strings.Join(args, " ")), " ")
	return writeProviderHookContextForEvent(stdout, hookFormatArg(args), event, fmt.Sprintf(
		"gc hook run: gc %s ran out of time after %s and its output was dropped; mail or work may be waiting\n", command, timeout))
}

// hookEventName returns the event that payload, what the provider sent a hook,
// names. A payload that is no JSON names none.
func hookEventName(payload []byte) string {
	var input primeHookInput
	_ = json.Unmarshal(payload, &input)
	return strings.TrimSpace(input.HookEventName)
}

// hookFormatArg returns the --hook-format among the arguments of a gc command.
func hookFormatArg(args []string) string {
	for i, arg := range args {
		if value, ok := strings.CutPrefix(arg, "--hook-format="); ok {
			return value
		}
		if arg == "--hook-format" && i+1 < len(args) {
			return args[i+1]
		}
	}
	return ""
}

func antigravityHookAdditionalContext(content string) map[string]any {
	return map[string]any{
		"injectSteps": []map[string]any{
			{"ephemeralMessage": strings.TrimRight(content, "\n")},
		},
	}
}

func codexHookOutput(eventName, content string) map[string]any {
	if strings.EqualFold(strings.TrimSpace(eventName), "Stop") {
		return map[string]any{
			"decision": "block",
			"reason":   strings.TrimRight(content, "\n"),
		}
	}
	return codexHookAdditionalContext(eventName, content)
}

func codexHookAdditionalContext(eventName, content string) map[string]any {
	if strings.TrimSpace(eventName) == "" {
		eventName = strings.TrimSpace(os.Getenv("GC_HOOK_EVENT_NAME"))
	}
	if strings.TrimSpace(eventName) == "" {
		eventName = "SessionStart"
	}
	return map[string]any{
		"hookSpecificOutput": map[string]any{
			"hookEventName":     eventName,
			"additionalContext": strings.TrimRight(content, "\n"),
		},
	}
}

func geminiHookAdditionalContext(content string) map[string]any {
	return map[string]any{
		"hookSpecificOutput": map[string]any{
			"additionalContext": strings.TrimRight(content, "\n"),
		},
	}
}

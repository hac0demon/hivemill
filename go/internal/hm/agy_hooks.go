package hm

import (
	"bytes"
	"encoding/json"
	"io"
)

type agyStopInput struct {
	ConversationID       string `json:"conversationId"`
	TranscriptPath       string `json:"transcriptPath"`
	ContinuationActive   bool   `json:"continuationActive"`
	LastAssistantMessage string `json:"lastAssistantMessage"`
	TerminationReason    string `json:"terminationReason"`
}

// AgyGateHook translates Antigravity's Stop hook payload into GateHook's HookInput
// and converts {"decision":"block","reason":...} into {"decision":"continue","reason":...}.
func (r *Runner) AgyGateHook(in io.Reader, out io.Writer) error {
	return r.runAgyStopHook(in, out, r.GateHook)
}

// AgyJudgeHook translates Antigravity's Stop hook payload into JudgeHook's HookInput
// and converts {"decision":"block","reason":...} into {"decision":"continue","reason":...}.
func (r *Runner) AgyJudgeHook(in io.Reader, out io.Writer) error {
	return r.runAgyStopHook(in, out, r.JudgeHook)
}

func (r *Runner) runAgyStopHook(in io.Reader, out io.Writer, fn func(io.Reader, io.Writer) error) error {
	raw, err := io.ReadAll(in)
	if err != nil {
		return err
	}
	var a agyStopInput
	if len(bytes.TrimSpace(raw)) > 0 {
		_ = json.Unmarshal(raw, &a)
	}
	claudeIn, err := json.Marshal(HookInput{
		SessionID:            a.ConversationID,
		TranscriptPath:       a.TranscriptPath,
		LastAssistantMessage: a.LastAssistantMessage,
		StopHookActive:       a.ContinuationActive,
	})
	if err != nil {
		return err
	}
	var buf bytes.Buffer
	if err := fn(bytes.NewReader(claudeIn), &buf); err != nil {
		return err
	}
	var res struct {
		Decision string `json:"decision"`
		Reason   string `json:"reason"`
	}
	if json.Unmarshal(bytes.TrimSpace(buf.Bytes()), &res) == nil && res.Decision == "block" {
		return json.NewEncoder(out).Encode(map[string]string{
			"decision": "continue",
			"reason":   res.Reason,
		})
	}
	_, err = io.WriteString(out, "{}\n")
	return err
}

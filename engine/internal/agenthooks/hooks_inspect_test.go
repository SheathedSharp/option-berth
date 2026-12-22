package agenthooks

import "testing"

func TestInspectClaudeStyleHooks(t *testing.T) {
	cases := []struct {
		name             string
		raw              string
		wantSessionStart bool
		wantPreTool      bool
		wantPostTool     bool
		wantStop         bool
		wantFull         bool
	}{
		{
			name: "plain oberth commands",
			raw: `{"hooks":{
				"PostToolUse":[{"hooks":[{"type":"command","command":"oberth hook post-tool","timeout":5}]}],
				"Stop":[{"hooks":[{"type":"command","command":"oberth hook stop","timeout":5}]}]
			}}`,
			wantPostTool: true,
			wantStop:     true,
		},
		{
			name: "full unified wiring with session-start and pre-tool",
			raw: `{"hooks":{
				"SessionStart":[{"hooks":[{"type":"command","command":"oberth hook session-start --host claude","timeout":5}]}],
				"PreToolUse":[{"hooks":[{"type":"command","command":"oberth hook pre-tool --host claude","timeout":5}]}],
				"PostToolUse":[{"hooks":[{"type":"command","command":"oberth hook post-tool --host claude","timeout":5}]}],
				"Stop":[{"hooks":[{"type":"command","command":"oberth hook stop --host claude","timeout":5}]}]
			}}`,
			wantSessionStart: true,
			wantPreTool:      true,
			wantPostTool:     true,
			wantStop:         true,
			wantFull:         true,
		},
		{
			name: "quoted path with spaces and flags",
			raw: `{"hooks":{
				"PostToolUse":[{"hooks":[{"type":"command","command":"'/Users/alice/my tools/oberth' hook post-tool --host claude"}]}],
				"Stop":[{"hooks":[{"type":"command","command":"\"C:\\Program Files\\oberth.exe\" hook stop --host claude"}]}]
			}}`,
			wantPostTool: true,
			wantStop:     true,
		},
		{
			name: "permissions allow-list mentioning both commands does not count",
			raw: `{"permissions":{"allow":[
				"Bash(oberth hook post-tool:*)",
				"Bash(oberth hook stop:*)"
			]}}`,
			wantPostTool: false,
			wantStop:     false,
		},
		{
			name: "swapped events do not satisfy complete wiring",
			raw: `{"hooks":{
				"PostToolUse":[{"hooks":[{"type":"command","command":"oberth hook stop"}]}],
				"Stop":[{"hooks":[{"type":"command","command":"oberth hook post-tool"}]}]
			}}`,
			wantPostTool: false,
			wantStop:     false,
		},
		{
			name: "partial post-tool only",
			raw: `{"hooks":{
				"PostToolUse":[{"hooks":[{"type":"command","command":"/usr/local/bin/oberth hook post-tool"}]}]
			}}`,
			wantPostTool: true,
			wantStop:     false,
		},
		{
			name:         "invalid json",
			raw:          `{not json`,
			wantPostTool: false,
			wantStop:     false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := InspectClaudeStyleHooks(tc.raw)
			if got.HasSessionStart != tc.wantSessionStart ||
				got.HasPreTool != tc.wantPreTool ||
				got.HasPostTool != tc.wantPostTool ||
				got.HasStop != tc.wantStop ||
				got.Full() != tc.wantFull {
				t.Fatalf("InspectClaudeStyleHooks() = %+v (full=%v), want session=%v pre=%v post=%v stop=%v full=%v",
					got, got.Full(), tc.wantSessionStart, tc.wantPreTool, tc.wantPostTool, tc.wantStop, tc.wantFull)
			}
		})
	}
}

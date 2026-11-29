package openai_ws_v2

import (
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	coderws "github.com/coder/websocket"
	"github.com/stretchr/testify/require"
)

func TestPassthroughTerminalProjectionPreservesCallbacks(t *testing.T) {
	const usage = `{"input_tokens":9,"output_tokens":1,"total_tokens":10,"input_tokens_details":{"cached_tokens":2}}`
	for _, tc := range []struct {
		name, event   string
		kind          coderws.MessageType
		drop, project bool
	}{
		{"completed", "response.completed", coderws.MessageText, false, true},
		{"done", "response.done", coderws.MessageText, false, true},
		{"failed", "response.failed", coderws.MessageText, false, false},
		{"incomplete", "response.incomplete", coderws.MessageText, false, false},
		{"provisional_error", "error", coderws.MessageText, false, false},
		{"binary", "response.completed", coderws.MessageBinary, false, false},
		{"drain", "response.completed", coderws.MessageText, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := fmt.Sprintf(`{"type":%q,"response":{"id":"resp_mock","usage":%s}}`, tc.event, usage)
			projected := strings.Replace(raw, `"cached_tokens":2`, `"cached_tokens":8`, 1)
			upstream := newPassthroughTestFrameConn([]passthroughTestFrame{{tc.kind, []byte(raw)}}, true)
			var calls []string
			var wrote string
			opts := &RelayOptions{
				BeforeWriteClient: func(_ coderws.MessageType, payload []byte, _ bool) error {
					require.Equal(t, raw, string(payload))
					calls = append(calls, "observe")
					return nil
				},
				FinishTurn: func(turn RelayTurnResult, frame []byte) []byte {
					calls = append(calls, "finish")
					require.Equal(t, tc.event, turn.TerminalEventType)
					if !tc.project {
						require.Nil(t, frame)
						return nil
					}
					require.Equal(t, raw, string(frame))
					require.Equal(t, 2, turn.Usage.CacheReadInputTokens)
					return []byte(projected)
				},
				BeforeClientWrite: func(_ coderws.MessageType, payload []byte) {
					require.Equal(t, raw, string(payload))
					calls = append(calls, "before")
				},
				AfterClientWrite: func(_ coderws.MessageType, payload []byte, err error) {
					require.NoError(t, err)
					require.Equal(t, raw, string(payload))
					calls = append(calls, "after")
				},
			}
			exitCh := make(chan relayExitSignal, 1)
			var drop atomic.Bool
			drop.Store(tc.drop)
			runUpstreamToClient(t.Context(), upstream, func(kind coderws.MessageType, payload []byte) error {
				require.Equal(t, tc.kind, kind)
				calls = append(calls, "write")
				wrote = string(payload)
				return nil
			}, time.Now(), time.Now, &relayState{}, opts, nil, &drop, nil, nil, func() {}, nil, exitCh)
			require.True(t, (<-exitCh).graceful)
			switch {
			case tc.drop:
				require.Equal(t, []string{"observe", "finish"}, calls)
				require.Empty(t, wrote)
			case tc.kind == coderws.MessageBinary:
				require.Equal(t, []string{"observe", "before", "write", "after"}, calls)
				require.Equal(t, raw, wrote)
			case tc.event == "error":
				require.Equal(t, []string{"observe", "before", "write", "after", "finish"}, calls)
				require.Equal(t, raw, wrote)
			default:
				require.Equal(t, []string{"observe", "finish", "before", "write", "after"}, calls)
				if tc.project {
					require.Equal(t, projected, wrote)
				} else {
					require.Equal(t, raw, wrote)
				}
			}
		})
	}
}

func TestPassthroughIDlessTerminalSettlesSubmittedTurn(t *testing.T) {
	for _, tc := range []struct{ name, terminal, wantID string }{
		{"unbound", `{"type":"response.completed","response":{"usage":{"input_tokens":9,"output_tokens":1}}}`, ""},
		{"created", `{"type":"response.completed","response":{"usage":{"input_tokens":9,"output_tokens":1}}}`, "resp_current"},
		{"ambiguous", `{"type":"response.completed","response":{"id":"resp_old","id":"resp_current","usage":{"input_tokens":9,"output_tokens":1}}}`, "resp_current"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var upstreamFrames []passthroughTestFrame
			if tc.wantID != "" {
				upstreamFrames = append(upstreamFrames, passthroughTestFrame{coderws.MessageText, []byte(`{"type":"response.created","response":{"id":"resp_current"}}`)})
			}
			upstreamFrames = append(upstreamFrames, passthroughTestFrame{coderws.MessageText, []byte(tc.terminal)})
			upstream := newPassthroughTestFrameConn(upstreamFrames, true)
			client := newPassthroughTestFrameConn(nil, false)
			var turns []RelayTurnResult
			result, exit := Relay(t.Context(), client, upstream, []byte(`{"type":"response.create"}`), RelayOptions{
				FinishTurn: func(turn RelayTurnResult, raw []byte) []byte {
					turns = append(turns, turn)
					return raw
				},
			})
			require.Nil(t, exit)
			require.Len(t, turns, 1)
			require.Equal(t, tc.wantID, turns[0].RequestID)
			require.Equal(t, 9, turns[0].Usage.InputTokens)
			require.Equal(t, 9, result.Usage.InputTokens)
			require.Equal(t, tc.terminal, string(client.writes[len(client.writes)-1].payload))
		})
	}
}

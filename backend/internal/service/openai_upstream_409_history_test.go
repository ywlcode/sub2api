//go:build unit

package service

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestOpenAIUpstream409HistoryRecovery(t *testing.T) {
	const route = "Cannot verify the previous task on this route. Keep the conversation and continue from the last confirmed progress; do not repeat completed tool actions."
	const account = "The upstream cannot safely continue this history on another account; restore the original account or provide complete readable context."
	const conflict = "Two results disagree for the same tool call. Provide the confirmed result or continue from the last verified checkpoint. Do not rerun completed actions."
	for _, tc := range []struct {
		name, message, input                      string
		disabled, rejectedAgain, retry, wrongCode bool
	}{
		{name: "unverified route", message: route, retry: true},
		{name: "foreign account", message: account, retry: true},
		{name: "one retry", message: route, retry: true, rejectedAgain: true},
		{name: "tool result conflict", message: conflict},
		{name: "unknown refusal", message: "Task delivery is pending."},
		{name: "different code", message: route, wrongCode: true},
		{name: "409 disabled", message: route, disabled: true},
		{name: "no history", message: route, input: `[{"role":"user","content":"task"}]`},
		{name: "current task encrypted", message: account, input: `[{"role":"user","content":"task"},{"type":"reasoning","encrypted_content":"current"}]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code := "continuation_context_unavailable"
			if tc.wrongCode {
				code = "unrelated_error"
			}
			reject := func() *http.Response {
				payload := fmt.Sprintf(`{"error":{"code":%q,"type":"invalid_request_error","message":%q}}`, code, tc.message)
				return &http.Response{StatusCode: http.StatusConflict, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(payload))}
			}
			second := newStreamLineageSSEResponse(encryptedSSERetryEvent(history200Success))
			if tc.rejectedAgain {
				second = reject()
			}
			upstream := &httpUpstreamSequenceRecorder{responses: []*http.Response{reject(), second}}
			svc := newStreamLineageHTTPService(upstream)
			svc.settingService = NewSettingService(&history400SettingsRepo{values: map[string]string{
				SettingKeyOpenAI409OmitEncryptedHistoryEnabled: fmt.Sprint(!tc.disabled),
			}}, svc.cfg)
			input := tc.input
			if input == "" {
				input = history400Input
			}
			body := history400Body(input, true)
			c, rec := newStreamLineageTestContext("history409")
			c.Set("api_key", &APIKey{ID: 7, AllowLongContext: true})
			ctx := svc.WithOpenAIAgentMessageRecovery(context.Background(), c, body, "history409", "gpt-5.1")
			c.Request = c.Request.WithContext(ctx)
			_, err := svc.Forward(ctx, c, newStreamLineageHTTPAccount(), body)
			if !tc.retry {
				require.Error(t, err)
				require.Equal(t, 1, upstream.callCount)
				return
			}
			require.Equal(t, 2, upstream.callCount, "%v", err)
			require.Equal(t, upstream.reqs[0].URL, upstream.reqs[1].URL)
			require.Nil(t, openAI400HistoryDiagnostic(c))
			require.True(t, openAIHistoryDiagnostic(c, openAI409HistoryDiagnosticKey).Applied)
			require.Equal(t, upstream.reqs[0].Header.Get("Authorization"), upstream.reqs[1].Header.Get("Authorization"))
			require.NotContains(t, string(upstream.bodies[1]), "AAAA-fixture-1111")
			require.Contains(t, string(upstream.bodies[1]), "visible reasoning one")
			for _, path := range []string{"input.2", "input.3", "input.4"} {
				require.JSONEq(t, gjson.GetBytes(body, path).Raw, gjson.GetBytes(upstream.bodies[1], path).Raw)
			}
			if tc.rejectedAgain {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				require.Contains(t, rec.Body.String(), "continued")
			}
		})
	}
}

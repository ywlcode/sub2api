package service

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestNormalizeOpenAIWebSearchHistoryRemovesOnlyInvalidActions(t *testing.T) {
	body := []byte(`{"model":"gpt-6.1-sol","large_number":9007199254740993,"input":[{"type":"web_search_call","id":"ws_search","status":"completed","action":{"type":"search","query":"kept"}},{"type":"web_search_call","id":"ws_other","status":"completed","action":{"type":"other","query":"removed"}},{"type":"web_search_call","id":"ws_find","status":"completed","action":{"type":"find","query":"removed"}},{"type":"web_search_call","id":"ws_open","status":"completed","action":{"type":"open_page","url":"https://example.test"}},{"type":"web_search_call","id":"ws_find_in_page","status":"completed","action":{"type":"find_in_page","query":"kept"}},{"type":"message","role":"user","content":"continue"}]}`)
	original := bytes.Clone(body)

	got, removed := NormalizeOpenAIWebSearchHistory(body)

	require.Equal(t, 2, removed)
	require.Equal(t, original, body)
	require.Equal(t, "9007199254740993", gjson.GetBytes(got, "large_number").Raw)
	input := gjson.GetBytes(got, "input")
	require.Len(t, input.Array(), 4)
	require.Equal(t, "ws_search", input.Array()[0].Get("id").String())
	require.Equal(t, "ws_open", input.Array()[1].Get("id").String())
	require.Equal(t, "ws_find_in_page", input.Array()[2].Get("id").String())
	require.Equal(t, "message", input.Array()[3].Get("type").String())

	again, removedAgain := NormalizeOpenAIWebSearchHistory(got)
	require.Zero(t, removedAgain)
	require.Equal(t, got, again)
}

func TestNormalizeOpenAIWebSearchHistoryLeavesUnchangedRequestsByteForByte(t *testing.T) {
	for _, body := range []string{
		` { "input" : "hello" } `,
		` { "input" : [ {"type":"message","role":"user","content":"web_search_call"} ] } `,
		`{"input":[{"type":"web_search_call","action":{"type":"search"}}]}`,
	} {
		got, removed := NormalizeOpenAIWebSearchHistory([]byte(body))
		require.Zero(t, removed)
		require.Equal(t, body, string(got))
	}
}

func TestNormalizeOpenAIWebSearchHistoryRefusesAmbiguousJSON(t *testing.T) {
	for _, body := range []string{
		`{"input":[{"type":"web_search_call","action":{"type":"other","type":"search"}}]}`,
		`{"input":[{"type":"message"}],"input":[{"type":"web_search_call","action":{"type":"other"}}]}`,
	} {
		got, removed := NormalizeOpenAIWebSearchHistory([]byte(body))
		require.Zero(t, removed)
		require.Equal(t, body, string(got))
	}
}

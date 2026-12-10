package service

import (
	"github.com/Wei-Shaw/sub2api/internal/pkg/jsonview"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

var openAIWebSearchActionTypes = map[string]struct{}{
	"search":       {},
	"open_page":    {},
	"find_in_page": {},
}

// NormalizeOpenAIWebSearchHistory removes malformed web_search_call items from
// Responses input arrays. Valid search actions and all other input items retain
// their original JSON representation.
func NormalizeOpenAIWebSearchHistory(body []byte) ([]byte, int) {
	inputHasInvalidSearchCall := false
	jsonview.Parse(body).ForEach(func(key, value gjson.Result) bool {
		if key.String() != "input" || !value.IsArray() {
			return true
		}
		value.ForEach(func(_, item gjson.Result) bool {
			if isInvalidOpenAIWebSearchCall(item) {
				inputHasInvalidSearchCall = true
				return false
			}
			return true
		})
		return !inputHasInvalidSearchCall
	})
	if !inputHasInvalidSearchCall || !openAIEncryptedJSONUnambiguous(body) {
		return body, 0
	}

	input := jsonview.Get(body, "input")
	encodedInput := []byte{'['}
	removed := 0
	input.ForEach(func(_, item gjson.Result) bool {
		if isInvalidOpenAIWebSearchCall(item) {
			removed++
			return true
		}
		if len(encodedInput) > 1 {
			encodedInput = append(encodedInput, ',')
		}
		encodedInput = append(encodedInput, item.Raw...)
		return true
	})
	encodedInput = append(encodedInput, ']')
	clean, err := sjson.SetRawBytes(body, "input", encodedInput)
	if err != nil {
		return body, 0
	}
	return clean, removed
}

func isInvalidOpenAIWebSearchCall(item gjson.Result) bool {
	if !item.IsObject() || item.Get("type").String() != "web_search_call" {
		return false
	}
	actionType := item.Get("action.type")
	if actionType.Type != gjson.String {
		return true
	}
	_, supported := openAIWebSearchActionTypes[actionType.String()]
	return !supported
}

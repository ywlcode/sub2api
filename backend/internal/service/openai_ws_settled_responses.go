package service

import (
	"context"
	"crypto/sha256"
	"errors"
	"sync"

	openaiwsv2 "github.com/Wei-Shaw/sub2api/internal/service/openai_ws_v2"
	coderws "github.com/coder/websocket"
	"github.com/tidwall/gjson"
)

// A physical socket never evicts a settlement and then accepts a new turn.
// Digests bound storage even for providers returning unusually long IDs.
const openAIWSSettledResponseLimit = 1024

var errOpenAIWSResponseHistoryFull = errors.New("upstream websocket cannot track further responses; reconnect")
var errOpenAIWSMixedResponseHistory = errors.New("upstream websocket frame mixes settled and new responses")

type openAIWSSettledResponses struct {
	mu      sync.Mutex
	ids     map[[sha256.Size]byte]struct{}
	retired bool
}

func (h *openAIWSSettledResponses) reusable() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return !h.retired
}

func (h *openAIWSSettledResponses) stale(frame []byte) (bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.ids) == 0 {
		return false, nil
	}
	if docs, repaired := splitOpenAIConcatenatedJSONDocuments(frame); repaired {
		staleCount := 0
		for _, doc := range docs {
			if h.knownDocument(doc) {
				staleCount++
			}
		}
		if staleCount > 0 && staleCount < len(docs) {
			return false, errOpenAIWSMixedResponseHistory
		}
		return staleCount == len(docs), nil
	}
	return h.knownDocument(frame), nil
}

// gjson.Get nominates a candidate cheaply on the streaming path. A match
// must pass an independent envelope walk before we suppress any bytes.
func (h *openAIWSSettledResponses) knownDocument(frame []byte) bool {
	id := gjson.GetBytes(frame, "response.id").Str
	if id == "" {
		id = gjson.GetBytes(frame, "response_id").Str
	}
	if id == "" {
		id = gjson.GetBytes(frame, "id").Str
	}
	if id == "" {
		return false
	}
	if _, seen := h.ids[sha256.Sum256([]byte(id))]; !seen {
		return false
	}
	event := gjson.GetBytes(frame, "type").Str
	verified, ok := openaiwsv2.FrameResponseID(frame, isOpenAIWSTerminalEvent(event) || event == "error")
	return ok && verified == id
}

func (h *openAIWSSettledResponses) remember(id string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.retired {
		return
	}
	if id == "" {
		h.retired = true
		return
	}
	if h.ids == nil {
		h.ids = make(map[[sha256.Size]byte]struct{})
	}
	h.ids[sha256.Sum256([]byte(id))] = struct{}{}
	h.retired = len(h.ids) >= openAIWSSettledResponseLimit
}

func (h *openAIWSSettledResponses) rememberTerminal(frame []byte) {
	id, _ := openaiwsv2.FrameResponseID(frame, true)
	h.remember(id)
}

// The relay owns this upstream connection for one downstream session. Filter
// here so request capture, timing, raw usage and client callbacks see the same
// accepted frames. A terminal with unknown identity is still delivered.
type openAIWSHistoryFrameConn struct {
	openaiwsv2.FrameConn
	settled openAIWSSettledResponses
}

func (c *openAIWSHistoryFrameConn) ReadFrame(ctx context.Context) (coderws.MessageType, []byte, error) {
	for {
		kind, payload, err := c.FrameConn.ReadFrame(ctx)
		if err != nil {
			return kind, payload, err
		}
		stale, err := c.settled.stale(payload)
		if err != nil {
			return kind, nil, err
		}
		if stale {
			continue
		}
		return kind, payload, nil
	}
}

func (c *openAIWSHistoryFrameConn) WriteFrame(ctx context.Context, kind coderws.MessageType, payload []byte) error {
	if !c.settled.reusable() && gjson.GetBytes(payload, "type").Str == "response.create" {
		return NewOpenAIWSClientCloseError(coderws.StatusTryAgainLater, "please reconnect before starting another turn", errOpenAIWSResponseHistoryFull)
	}
	return c.FrameConn.WriteFrame(ctx, kind, payload)
}

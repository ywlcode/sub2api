package service

import (
	"context"
	"crypto/sha256"
	"sync"

	openaiwsv2 "github.com/Wei-Shaw/sub2api/internal/service/openai_ws_v2"
	coderws "github.com/coder/websocket"
	"github.com/tidwall/gjson"
)

// Settled response IDs only protect max_cache projection from a late duplicate
// terminal. They are bounded because a physical socket may serve many turns.
// Digests bound storage even for providers returning unusually long IDs.
const openAIWSSettledResponseLimit = 1024

type openAIWSSettledResponses struct {
	mu      sync.Mutex
	ids     map[[sha256.Size]byte]struct{}
	order   [][sha256.Size]byte
	next    int
	enabled bool
}

// setEnabled scopes filtering history to the current cache-billing mode. A
// mode transition drops the old history so an upstream-billed turn can never
// inherit filtering from an earlier projected turn.
func (h *openAIWSSettledResponses) setEnabled(enabled bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.enabled == enabled {
		return
	}
	h.enabled = enabled
	h.ids = nil
	h.order = nil
	h.next = 0
}

func (h *openAIWSSettledResponses) stale(frame []byte) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.enabled || len(h.ids) == 0 {
		return false
	}
	if docs, repaired := splitOpenAIConcatenatedJSONDocuments(frame); repaired {
		if len(docs) == 0 {
			return false
		}
		for _, doc := range docs {
			if !h.knownDocument(doc) {
				// A mixed frame may contain the next turn's actual response.
				// Deliver the complete provider frame unchanged.
				return false
			}
		}
		return true
	}
	return h.knownDocument(frame)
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
	if id == "" {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.enabled {
		return
	}
	key := sha256.Sum256([]byte(id))
	if _, exists := h.ids[key]; exists {
		return
	}
	if h.ids == nil {
		h.ids = make(map[[sha256.Size]byte]struct{})
	}
	if len(h.order) < openAIWSSettledResponseLimit {
		h.order = append(h.order, key)
	} else {
		delete(h.ids, h.order[h.next])
		h.order[h.next] = key
		h.next = (h.next + 1) % len(h.order)
	}
	h.ids[key] = struct{}{}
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
		if err != nil || !c.settled.stale(payload) {
			return kind, payload, err
		}
	}
}

func (c *openAIWSHistoryFrameConn) WriteFrame(ctx context.Context, kind coderws.MessageType, payload []byte) error {
	return c.FrameConn.WriteFrame(ctx, kind, payload)
}

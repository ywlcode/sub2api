package service

import (
	"context"
	"encoding/json"

	openaiwsv2 "github.com/Wei-Shaw/sub2api/internal/service/openai_ws_v2"
	coderws "github.com/coder/websocket"
)

// The Encoder includes a newline. Map writes on a timezone-bound connection
// used json.Marshal, while wsjson.Write and the direct SSE writer included it.
func (c *openAIWSConn) mapFrame(encoded []byte) openAIWSPreparedJSON {
	if c != nil {
		if ws, ok := c.ws.(*coderOpenAIWSClientConn); ok && ws.timezoneBinding != nil {
			return encoded[: len(encoded)-1 : len(encoded)-1]
		}
	}
	return encoded
}

// An observed write only accepts storage owned by the request: the native
// forwarder's encoding or a complete ingress frame. In particular, never wrap
// the scratch slice passed to an encoding/json Encoder's Writer.Write.
type openAIWSObservedRequest struct {
	raw     []byte
	ingress bool
	observe func([]byte)
}

func writeOpenAIWSRequest(ctx context.Context, conn openAIWSClientConn, value any) error {
	var raw []byte
	var observe func([]byte)
	switch v := value.(type) {
	case openAIWSObservedRequest:
		raw, observe = v.raw, v.observe
		if v.ingress {
			value = json.RawMessage(raw)
		} else {
			value = openAIWSPreparedJSON(raw)
		}
	case openAIWSPreparedJSON:
		raw = v
	default:
		return conn.WriteJSON(ctx, value)
	}
	if c, ok := conn.(*coderOpenAIWSClientConn); ok {
		return c.writeJSON(ctx, value, observe)
	}
	if observe != nil {
		observe(raw)
	}
	// Other WriteJSON implementations may use a standard JSON encoder.
	// RawMessage keeps a prepared object from being encoded as base64.
	return conn.WriteJSON(ctx, json.RawMessage(raw))
}

// Passthrough writes both text and binary frames. Install this on the actual
// upstream connection, inside the admission and timeout wrappers.
type openAIWSObservedFrameConn struct {
	openaiwsv2.FrameConn
	observe func([]byte)
}

func (c *openAIWSObservedFrameConn) WriteFrame(ctx context.Context, kind coderws.MessageType, raw []byte) error {
	if ws, ok := c.FrameConn.(*coderOpenAIWSClientConn); ok {
		return ws.writeFrame(ctx, kind, raw, c.observe)
	}
	c.observe(raw)
	return c.FrameConn.WriteFrame(ctx, kind, raw)
}

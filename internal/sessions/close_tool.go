package sessions

import (
	"context"
	"encoding/json"
	"log/slog"

	"github.com/angel-manuel/whatsapp-mcp-docker/internal/mcp"
)

// SessionCloseToolName is the MCP tool a tenant calls to close its own
// session.
const SessionCloseToolName = "session_close"

const sessionCloseDescription = "DESTRUCTIVE and irreversible. Closes this session: unlinks this device from the WhatsApp account " +
	"(best-effort; it needs the session online, and remote_logout:false means the phone may still list the device under " +
	"Linked devices until removed there), then permanently deletes everything this session stores — the device keys, " +
	"the chat and message cache, and all downloaded or uploaded media. Requires confirm:true. " +
	"Afterwards the bearer token used for this call is unknown again: the next request made with it implicitly creates a " +
	"brand-new, empty, unpaired session, which must be paired again with pairing_start."

var sessionCloseSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    "confirm": {
      "type": "boolean",
      "description": "Must be true. Guards against closing the session by accident."
    }
  },
  "required": ["confirm"],
  "additionalProperties": false
}`)

// SessionCloseResult is the structured output of session_close.
type SessionCloseResult struct {
	Closed bool `json:"closed"`
	// RemoteLogout reports whether the device was unlinked from the phone.
	RemoteLogout bool `json:"remote_logout"`
}

// sessionCloseTool builds the session_close tool for session id. It is
// exempt from the pairing gate: closing an unpaired session is valid.
func sessionCloseTool(id string, closeFn func(context.Context, string) (Deleted, error), log *slog.Logger) mcp.Tool {
	return mcp.Tool{
		Name:        SessionCloseToolName,
		Description: sessionCloseDescription,
		InputSchema: sessionCloseSchema,
		Destructive: true,
		Handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			var in struct {
				Confirm bool `json:"confirm"`
			}
			if len(args) > 0 {
				if err := json.Unmarshal(args, &in); err != nil {
					return mcp.InvalidArgumentError("arguments must be {\"confirm\": true}"), nil
				}
			}
			if !in.Confirm {
				return mcp.InvalidArgumentError("session_close deletes this session and all its data; pass confirm:true to proceed"), nil
			}
			res, err := closeFn(ctx, id)
			if err != nil {
				log.Error("session_close failed",
					slog.String("event_type", "sessions.close_failed"),
					slog.String("err", err.Error()))
				return mcp.InternalError("closing the session failed; see the server log"), nil
			}
			return SessionCloseResult{Closed: true, RemoteLogout: res.RemoteLogout}, nil
		},
	}
}

package bridge

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"

	"github.com/coder/websocket"
)

// batchError is the RFD's answer to a JSON array frame.
var batchError = []byte(`{"jsonrpc":"2.0","id":null,"error":{"code":-32600,"message":"batch requests are not supported"}}`)

// errClientGone marks a failed write to the client, so it isn't mistaken for
// the agent ending the session.
var errClientGone = errors.New("writing to the client failed")

// OneLine replaces raw CR and LF with spaces, so one frame can never become
// two lines. In valid JSON those bytes can only be whitespace between tokens.
func OneLine(data []byte) []byte {
	data = bytes.ReplaceAll(data, []byte{'\n'}, []byte{' '})
	return bytes.ReplaceAll(data, []byte{'\r'}, []byte{' '})
}

// CloseReason is what the bridge reports when ctx is cancelled for a known
// reason (e.g. the pairing was revoked).
type CloseReason struct {
	Code   websocket.StatusCode
	Reason string
}

type reasonKey struct{}

// WithCloseReason attaches the close status to use if ctx is cancelled.
func WithCloseReason(ctx context.Context, r *CloseReason) context.Context {
	return context.WithValue(ctx, reasonKey{}, r)
}

// Serve copies frames between ws and stream until either side ends or ctx is
// cancelled, then stops the agent and closes the WebSocket.
func Serve(ctx context.Context, ws *websocket.Conn, stream Stream, log *slog.Logger) {
	// coder/websocket closes the connection outright when a Read's context is
	// cancelled, so I/O gets its own context and ctx is watched separately;
	// that way a revoked pairing still receives a proper close frame.
	ioCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	defer stream.Close()

	closeCode, closeReason := websocket.StatusNormalClosure, ""
	agentDone := make(chan error, 1)

	go func() { // agent -> client
		for {
			line, err := stream.Recv()
			if err != nil {
				agentDone <- err
				return
			}
			if err := ws.Write(ioCtx, websocket.MessageText, line); err != nil {
				agentDone <- errClientGone
				return
			}
		}
	}()

	clientDone := make(chan error, 1)
	go func() { // client -> agent
		for {
			typ, data, err := ws.Read(ioCtx)
			if err != nil {
				clientDone <- err
				return
			}
			if typ != websocket.MessageText {
				continue // binary frames are ignored (RFD)
			}
			if t := bytes.TrimLeft(data, " \t\r\n"); len(t) > 0 && t[0] == '[' {
				if err := ws.Write(ioCtx, websocket.MessageText, batchError); err != nil {
					clientDone <- err
					return
				}
				continue
			}
			if err := stream.Send(OneLine(data)); err != nil {
				clientDone <- err
				return
			}
		}
	}()

	select {
	case err := <-agentDone:
		switch {
		case errors.Is(err, errClientGone):
			log.Debug("client connection lost")
		case errors.Is(err, ErrTooLarge):
			closeCode, closeReason = websocket.StatusMessageTooBig, "agent message too large"
		case err != nil && !errors.Is(err, io.EOF):
			log.Warn("reading from agent", "err", err)
			closeCode, closeReason = websocket.StatusInternalError, "agent error"
		default:
			log.Warn("agent ended the session")
			closeCode, closeReason = websocket.StatusInternalError, "agent exited"
		}
	case err := <-clientDone:
		status := websocket.CloseStatus(err)
		switch {
		case status == websocket.StatusMessageTooBig:
			closeCode, closeReason = websocket.StatusMessageTooBig, "client message too large"
		case status == -1:
			log.Debug("client connection lost", "err", err)
		default:
			log.Debug("client closed", "status", status)
		}
	case <-ctx.Done():
		if r, ok := ctx.Value(reasonKey{}).(*CloseReason); ok && r.Code != 0 {
			closeCode, closeReason = r.Code, r.Reason
		} else {
			closeCode, closeReason = websocket.StatusGoingAway, "relay shutting down"
		}
	}
	stream.Close()
	ws.Close(closeCode, closeReason)
}

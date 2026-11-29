package httpapi

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"time"
)

func (a *API) stream(w http.ResponseWriter, r *http.Request) {
	select {
	case a.streams <- struct{}{}:
		defer func() { <-a.streams }()
	default:
		writeProblem(w, http.StatusServiceUnavailable, "stream_limit", "Too many streams")
		return
	}
	if _, ok := w.(http.Flusher); !ok {
		writeProblem(w, http.StatusInternalServerError, "stream_unavailable", "Streaming is unavailable")
		return
	}
	initial, err := a.snapshot(r.Context())
	if err != nil {
		writeOperationProblem(w, err)
		return
	}
	last, err := json.Marshal(initial)
	if err != nil {
		writeOperationProblem(w, err)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("X-Accel-Buffering", "no")
	writer := http.NewResponseController(w)
	send := func(format string, args ...any) bool {
		_ = writer.SetWriteDeadline(time.Now().Add(5 * time.Second))
		defer writer.SetWriteDeadline(time.Time{})
		if _, err := fmt.Fprintf(w, format, args...); err != nil {
			return false
		}
		return writer.Flush() == nil
	}
	sendSnapshot := func(data []byte) bool {
		id := a.eventID.Add(1)
		return send("id: %s-%d\nevent: snapshot\ndata: %s\n\n", a.ops.epoch, id, data)
	}
	if !send("retry: 1500\n\n") || !sendSnapshot(last) {
		return
	}
	poll := time.NewTicker(500 * time.Millisecond)
	defer poll.Stop()
	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-a.ops.ctx.Done():
			return
		case <-heartbeat.C:
			if !send(": heartbeat\n\n") {
				return
			}
		case <-poll.C:
			current, err := a.snapshot(r.Context())
			if err != nil {
				return
			}
			data, err := json.Marshal(current)
			if err != nil {
				return
			}
			if !bytes.Equal(last, data) {
				if !sendSnapshot(data) {
					return
				}
				last = data
			}
		}
	}
}

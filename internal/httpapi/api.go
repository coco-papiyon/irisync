package httpapi

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/coco-papiyon/irisync/internal/config"
	"github.com/coco-papiyon/irisync/internal/state"
	"github.com/coco-papiyon/irisync/internal/syncplan"
)

var ErrInvalidConfig = errors.New("invalid configuration")

type Configuration struct {
	Listen               string        `json:"listen"`
	MinDelay             string        `json:"min_delay"`
	IdleDelay            string        `json:"idle_delay"`
	MaxDelay             string        `json:"max_delay"`
	FullScanInterval     string        `json:"full_scan_interval"`
	RetryInterval        string        `json:"retry_interval"`
	MaxFileSize          int64         `json:"max_file_size"`
	MaxConcurrentPairs   int           `json:"max_concurrent_pairs"`
	MaxTransfersPerPair  int           `json:"max_transfers_per_pair"`
	HistoryRetentionDays int           `json:"history_retention_days"`
	Pairs                []StartupView `json:"pairs"`
}

type StartupView struct {
	ID           string         `json:"id"`
	Mode         config.Startup `json:"startup_mode"`
	MaxFileSize  int64          `json:"max_file_size"`
	ExcludeCount int            `json:"exclude_count"`
}

type Backend struct {
	Manager      *syncplan.PairManager
	Store        *state.Store
	Config       func() Configuration
	Reload       func() error
	Startup      func(string, config.Startup) error
	HistoryError func()
}

type API struct {
	handler http.Handler
	backend Backend
	cancel  context.CancelFunc
	ops     *operations
	streams chan struct{}
	eventID atomic.Uint64
}

func New(ctx context.Context, endpoint Endpoint, backend Backend) (*API, error) {
	var nonce [12]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return nil, errors.New("could not create HTTP server identifier")
	}
	ctx, cancel := context.WithCancel(ctx)
	record := func(op operation) {
		event := state.Event{Pair: op.Pair, Kind: "http_" + op.Kind, Outcome: op.State, OperationID: op.ID}
		if op.Error != nil {
			event.ErrorCode = op.Error.Code
		}
		writeCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer stop()
		if err := backend.Store.RecordEvent(writeCtx, event, state.Counters{}); err != nil && backend.HistoryError != nil {
			backend.HistoryError()
		}
	}
	a := &API{backend: backend, cancel: cancel, ops: newOperations(ctx, hex.EncodeToString(nonce[:]), record),
		streams: make(chan struct{}, 16)}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/status", requireMethod(http.MethodGet, a.status))
	mux.HandleFunc("/api/v1/pairs", requireMethod(http.MethodGet, a.pairs))
	mux.HandleFunc("/api/v1/pairs/{id}", requireMethod(http.MethodGet, a.pair))
	for _, action := range []string{"start", "stop", "sync", "startup"} {
		method := http.MethodPost
		if action == "startup" {
			method = http.MethodPut
		}
		mux.HandleFunc("/api/v1/pairs/{id}/"+action, requireMethod(method, func(w http.ResponseWriter, r *http.Request) {
			a.pairOperation(w, r, action)
		}))
	}
	mux.HandleFunc("/api/v1/operations/{id}", requireMethod(http.MethodGet, a.operation))
	mux.HandleFunc("/api/v1/config", requireMethod(http.MethodGet, a.configuration))
	mux.HandleFunc("/api/v1/config/reload", requireMethod(http.MethodPost, a.reload))
	mux.HandleFunc("/api/v1/stream", requireMethod(http.MethodGet, a.stream))
	mux.HandleFunc("/api/v1/events", allowQueries(http.MethodGet, a.events))
	mux.HandleFunc("/api/v1/metrics", allowQueries(http.MethodGet, a.metrics))
	mux.HandleFunc("/api/v1/pairs/{id}/files", allowQueries(http.MethodGet, a.pairFiles))
	mux.HandleFunc("/api/v1/pairs/{id}/files/history", allowQueries(http.MethodGet, a.fileHistory))
	mux.HandleFunc("/api/v1/pairs/{id}/conflicts", allowQueries(http.MethodGet, a.conflicts))
	mux.HandleFunc("/api/v1/conflicts", allowQueries(http.MethodGet, a.conflicts))
	mux.HandleFunc("/api/v1/conflicts/{id}", requireMethod(http.MethodGet, a.conflict))
	mux.HandleFunc("/api/v1/conflicts/{id}/diff", requireMethod(http.MethodGet, a.conflictDiff))
	mux.HandleFunc("/api/v1/conflicts/{id}/review", requireMethod(http.MethodPut, a.reviewConflict))
	if dashboardEnabled {
		mux.HandleFunc("/{$}", dashboard)
		mux.HandleFunc("/assets/", dashboard)
	}
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeProblem(w, http.StatusNotFound, "not_found", "Endpoint not found")
	})
	a.handler = endpoint.protect(mux)
	return a, nil
}

func (a *API) Close() {
	a.cancel()
	<-a.ops.done
}

func (a *API) ServeHTTP(w http.ResponseWriter, r *http.Request) { a.handler.ServeHTTP(w, r) }

type problem struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func writeProblem(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, struct {
		Error problem `json:"error"`
	}{problem{code, message}})
}

func operationProblem(err error) (int, problem) {
	switch {
	case errors.Is(err, syncplan.ErrUnknownPair):
		return http.StatusNotFound, problem{"unknown_pair", "Pair not found"}
	case errors.Is(err, syncplan.ErrPairNotReady):
		return http.StatusConflict, problem{"pair_not_ready", "Pair cannot run a manual scan"}
	case errors.Is(err, ErrInvalidConfig):
		return http.StatusBadRequest, problem{"invalid_config", "Configuration was rejected"}
	case errors.Is(err, context.Canceled):
		return http.StatusServiceUnavailable, problem{"operation_canceled", "Operation was canceled"}
	default:
		return http.StatusInternalServerError, problem{"operation_failed", "Operation failed"}
	}
}

func writeOperationProblem(w http.ResponseWriter, err error) {
	status, p := operationProblem(err)
	writeProblem(w, status, p.Code, p.Message)
}

func requireMethod(method string, next http.HandlerFunc) http.HandlerFunc {
	return allowQueries(method, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RawQuery != "" || r.URL.ForceQuery {
			writeProblem(w, http.StatusBadRequest, "invalid_query", "This endpoint does not accept query parameters")
			return
		}
		next(w, r)
	})
}

func allowQueries(method string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != method {
			w.Header().Set("Allow", method)
			writeProblem(w, http.StatusMethodNotAllowed, "method_not_allowed", "Method not allowed")
			return
		}
		next(w, r)
	}
}

func readJSON(w http.ResponseWriter, r *http.Request, dst any, optional bool) bool {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 16<<10))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeProblem(w, http.StatusRequestEntityTooLarge, "body_too_large", "Request body is too large")
		} else {
			writeProblem(w, http.StatusBadRequest, "invalid_body", "Could not read request body")
		}
		return false
	}
	raw = bytes.TrimSpace(raw)
	if optional && len(raw) == 0 {
		return true
	}
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "application/json" {
		writeProblem(w, http.StatusUnsupportedMediaType, "invalid_content_type", "Use application/json")
		return false
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if len(raw) == 0 || raw[0] != '{' || decoder.Decode(dst) != nil || decoder.Decode(new(json.RawMessage)) != io.EOF {
		writeProblem(w, http.StatusBadRequest, "invalid_body", "Invalid JSON request")
		return false
	}
	return true
}

type pairView struct {
	syncplan.PairStatus
	Progress state.RuntimeProgress `json:"progress"`
}

type statusView struct {
	Pairs      []pairView  `json:"pairs"`
	Operations []operation `json:"operations"`
}

func (a *API) views(ctx context.Context, id string) ([]pairView, error) {
	pairs, err := a.backend.Manager.Status(id)
	if err != nil {
		return nil, err
	}
	out := make([]pairView, 0, len(pairs))
	for _, pair := range pairs {
		progress, err := a.backend.Store.RuntimeProgress(ctx, pair.ID)
		if err != nil {
			return nil, err
		}
		out = append(out, pairView{PairStatus: pair, Progress: progress})
	}
	return out, nil
}

func (a *API) snapshot(ctx context.Context) (statusView, error) {
	pairs, err := a.views(ctx, "")
	return statusView{Pairs: pairs, Operations: a.ops.all()}, err
}

func (a *API) status(w http.ResponseWriter, r *http.Request) {
	snapshot, err := a.snapshot(r.Context())
	if err != nil {
		writeOperationProblem(w, err)
		return
	}
	writeJSON(w, http.StatusOK, snapshot)
}

func (a *API) pairs(w http.ResponseWriter, r *http.Request) {
	pairs, err := a.views(r.Context(), "")
	if err != nil {
		writeOperationProblem(w, err)
		return
	}
	writeJSON(w, http.StatusOK, pairs)
}

func (a *API) pair(w http.ResponseWriter, r *http.Request) {
	pairs, err := a.views(r.Context(), r.PathValue("id"))
	if err != nil {
		writeOperationProblem(w, err)
		return
	}
	writeJSON(w, http.StatusOK, pairs[0])
}

func (a *API) configuration(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, a.backend.Config())
}

func (a *API) operation(w http.ResponseWriter, r *http.Request) {
	op, exists := a.ops.get(r.PathValue("id"))
	if !exists {
		writeProblem(w, http.StatusNotFound, "unknown_operation", "Operation not found")
		return
	}
	writeJSON(w, http.StatusOK, op)
}

func (a *API) accept(w http.ResponseWriter, kind, pair string, work func() (func(context.Context) error, error)) {
	op, ok := a.ops.submit(kind, pair, work)
	if !ok {
		writeProblem(w, http.StatusServiceUnavailable, "queue_full", "Operation queue is unavailable")
		return
	}
	w.Header().Set("Location", "/api/v1/operations/"+op.ID)
	writeJSON(w, http.StatusAccepted, op)
}

func (a *API) reload(w http.ResponseWriter, r *http.Request) {
	if readJSON(w, r, new(struct{}), true) {
		a.accept(w, "reload", "", func() (func(context.Context) error, error) { return nil, a.backend.Reload() })
	}
}

func (a *API) pairOperation(w http.ResponseWriter, r *http.Request, kind string) {
	pair := r.PathValue("id")
	manager := a.backend.Manager
	if _, err := manager.Status(pair); err != nil {
		writeOperationProblem(w, err)
		return
	}
	switch kind {
	case "start":
		if readJSON(w, r, new(struct{}), true) {
			a.accept(w, kind, pair, func() (func(context.Context) error, error) { return nil, manager.Start(pair) })
		}
	case "stop":
		var body struct {
			Immediate bool `json:"immediate"`
		}
		if readJSON(w, r, &body, true) {
			a.accept(w, kind, pair, func() (func(context.Context) error, error) { return nil, manager.Stop(pair, body.Immediate) })
		}
	case "sync":
		if !readJSON(w, r, new(struct{}), true) {
			return
		}
		if err := manager.CheckManualScan(pair); err != nil {
			writeOperationProblem(w, err)
			return
		}
		a.accept(w, kind, pair, func() (func(context.Context) error, error) { return manager.RequestScan(pair) })
	case "startup":
		var body struct {
			Mode json.RawMessage `json:"mode"`
		}
		if !readJSON(w, r, &body, false) {
			return
		}
		var mode config.Startup
		if !bytes.Equal(bytes.TrimSpace(body.Mode), []byte("null")) && (json.Unmarshal(body.Mode, &mode) != nil ||
			(mode != config.Start && mode != config.Stop && mode != config.Restore)) {
			writeProblem(w, http.StatusBadRequest, "invalid_startup", "Use start, stop, restore, or null")
			return
		}
		a.accept(w, kind, pair, func() (func(context.Context) error, error) { return nil, a.backend.Startup(pair, mode) })
	}
}

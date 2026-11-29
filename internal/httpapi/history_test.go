package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coco-papiyon/irisync/internal/state"
)

func TestHistoryAPIExposesBoundedPagesAndRecordedOperations(t *testing.T) {
	ctx := context.Background()
	backend := testBackend(t)
	for _, path := range []string{"old/file.txt", "another.txt", "old/file.txt"} {
		if err := backend.Store.RecordEvent(ctx, state.Event{Pair: "pair", Path: path, Kind: "create", Outcome: "confirmed"}, state.Counters{Applied: 1}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := backend.Store.Enqueue(ctx, "pair", "waiting.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := backend.Store.Enqueue(ctx, "pair", "other file.txt"); err != nil {
		t.Fatal(err)
	}
	endpoint, err := NewEndpoint("127.0.0.1:8080", "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(newTestAPI(t, endpoint, backend))
	defer server.Close()
	client, root := server.Client(), server.URL+"/api/v1"

	history := root + "/pairs/pair/files/history?path=old%2Ffile.txt&limit=1"
	raw, _ := exchange(t, client, http.MethodGet, history, "", nil, http.StatusOK)
	var first idPage[state.Event]
	if err := json.Unmarshal(raw, &first); err != nil || len(first.Items) != 1 || first.NextBefore == 0 || first.Items[0].Path != "old/file.txt" {
		t.Fatalf("file history page: %s %v", raw, err)
	}
	raw, _ = exchange(t, client, http.MethodGet, fmt.Sprintf("%s&before=%d", history, first.NextBefore), "", nil, http.StatusOK)
	var second idPage[state.Event]
	if err := json.Unmarshal(raw, &second); err != nil || len(second.Items) != 1 || second.Items[0].ID >= first.NextBefore || second.NextBefore != 0 {
		t.Fatalf("file history cursor: %s %v", raw, err)
	}
	raw, _ = exchange(t, client, http.MethodGet, root+"/pairs/pair/files?limit=1", "", nil, http.StatusOK)
	if !strings.Contains(string(raw), `"next_after":"other file.txt"`) {
		t.Fatalf("file list cursor: %s", raw)
	}
	raw, _ = exchange(t, client, http.MethodGet, root+"/pairs/pair/files?limit=1&after=other%20file.txt", "", nil, http.StatusOK)
	if !strings.Contains(string(raw), `"path":"waiting.txt","baseline":null`) || strings.Contains(string(raw), `"next_after"`) {
		t.Fatalf("queued file list: %s", raw)
	}
	raw, _ = exchange(t, client, http.MethodGet, root+"/events?pair=pair&limit=3", "", nil, http.StatusOK)
	var all idPage[state.Event]
	if err := json.Unmarshal(raw, &all); err != nil || len(all.Items) != 3 || all.NextBefore != 0 {
		t.Fatalf("last events page: %s %v", raw, err)
	}
	raw, _ = exchange(t, client, http.MethodGet, root+"/metrics?pair=pair", "", nil, http.StatusOK)
	if !strings.Contains(string(raw), `"applied_files":3`) {
		t.Fatalf("metrics: %s", raw)
	}
	for _, query := range []string{"limit=501", "limit=1&limit=2", "before=-1", "access_token=ignored", "kind=unknown"} {
		exchange(t, client, http.MethodGet, root+"/events?"+query, "", nil, http.StatusBadRequest)
	}
	exchange(t, client, http.MethodGet, root+"/pairs/pair/files/history?path=..%2Foutside", "", nil, http.StatusBadRequest)
	_, headers := exchange(t, client, http.MethodPost, root+"/config/reload", "", nil, http.StatusAccepted)
	op := awaitOperation(t, client, server.URL+headers.Get("Location"))
	raw, _ = exchange(t, client, http.MethodGet, root+"/events?kind=operation&limit=1", "", nil, http.StatusOK)
	var events idPage[state.Event]
	if err := json.Unmarshal(raw, &events); err != nil || len(events.Items) != 1 || events.Items[0].OperationID != op.ID ||
		events.Items[0].Kind != "http_reload" || events.Items[0].ErrorCode != "invalid_config" || events.NextBefore != 0 {
		t.Fatalf("operation history: %s %v", raw, err)
	}
}

func TestConflictAPIReviewIsIdempotentAndOldDiffIsUnavailable(t *testing.T) {
	ctx := context.Background()
	backend := testBackend(t)
	file := state.File{Kind: "file", ModTime: time.Now(), Size: 4}
	id, err := backend.Store.Enqueue(ctx, "pair", "conflict.txt")
	if err != nil {
		t.Fatal(err)
	}
	attempt, err := backend.Store.Claim(ctx, id, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	transfer := state.TransferAttempt{ID: "confirmed", QueueID: id, Attempt: attempt, PairID: "pair", Path: "conflict.txt",
		Details: state.TransferDetails{RootIdentity: "sensitive_root_identifier", Direction: "local-to-remote",
			Source: file, Destination: &file, Expected: file, Conflict: "both_updated",
			TemporaryName: ".irisync-transfer-temp", RecoveryName: ".irisync-transfer-proof"}}
	if err := backend.Store.BeginTransfer(ctx, transfer); err != nil {
		t.Fatal(err)
	}
	if err := backend.Store.PermitTransfer(ctx, transfer.ID); err != nil {
		t.Fatal(err)
	}
	if err := backend.Store.Apply(ctx, state.ConfirmedResult{QueueID: id, Attempt: attempt, TransferAttemptID: transfer.ID, Baseline: file}); err != nil {
		t.Fatal(err)
	}
	if err := backend.Store.ObserveConflict(ctx, state.Event{
		Pair: "pair", Path: "unresolved.txt", Kind: "conflict", Outcome: "unresolved", OperationID: "unresolved",
	}, "both_updated"); err != nil {
		t.Fatal(err)
	}
	endpoint, err := NewEndpoint("127.0.0.1:8080", "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(newTestAPI(t, endpoint, backend))
	defer server.Close()
	client := server.Client()
	root := server.URL + "/api/v1"
	conflict := root + "/conflicts/" + transfer.ID
	list := root + "/pairs/pair/conflicts?limit=1"
	raw, _ := exchange(t, client, http.MethodGet, list, "", nil, http.StatusOK)
	var first idPage[state.ConflictHistory]
	if err := json.Unmarshal(raw, &first); err != nil || len(first.Items) != 1 || first.Items[0].Attempt != "unresolved" || first.NextBefore == 0 {
		t.Fatalf("conflict list cursor: %s %v", raw, err)
	}
	raw, _ = exchange(t, client, http.MethodGet, fmt.Sprintf("%s&before=%d", list, first.NextBefore), "", nil, http.StatusOK)
	var last idPage[state.ConflictHistory]
	if err := json.Unmarshal(raw, &last); err != nil || len(last.Items) != 1 || last.Items[0].Attempt != transfer.ID || last.NextBefore != 0 {
		t.Fatalf("last conflict page: %s %v", raw, err)
	}
	for i := 0; i < 2; i++ {
		exchange(t, client, http.MethodPut, conflict+"/review", "", nil, http.StatusOK)
	}
	raw, _ = exchange(t, client, http.MethodGet, conflict, "", nil, http.StatusOK)
	var detail state.ConflictDetail
	if err := json.Unmarshal(raw, &detail); err != nil || !detail.Reviewed || detail.Winner == nil || *detail.Winner != "local" ||
		detail.Remote == nil || strings.Contains(string(raw), "sensitive_root_identifier") {
		t.Fatalf("conflict details: %s %v", raw, err)
	}
	raw, _ = exchange(t, client, http.MethodGet, conflict+"/diff", "", nil, http.StatusOK)
	if !strings.Contains(string(raw), `"reason":"snapshot_unavailable"`) {
		t.Fatalf("legacy diff: %s", raw)
	}
	exchange(t, client, http.MethodPut, root+"/conflicts/unknown/review", "", nil, http.StatusNotFound)
	results, err := backend.Store.OperationHistory(ctx, "pair", 0, 10)
	if err != nil || len(results) != 1 || results[0].Kind != "http_review" {
		t.Fatalf("review history: %+v %v", results, err)
	}
}

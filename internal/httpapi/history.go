package httpapi

import (
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/coco-papiyon/irisync/internal/scan"
	"github.com/coco-papiyon/irisync/internal/state"
)

type historyQuery struct {
	pair, path, after, kind string
	before, generation      int64
	limit                   int
}

func parseHistoryQuery(w http.ResponseWriter, r *http.Request, allowed ...string) (historyQuery, bool) {
	q := historyQuery{limit: 100}
	values, err := url.ParseQuery(r.URL.RawQuery)
	if err == nil && !r.URL.ForceQuery {
		err = q.assign(values, allowed)
	}
	if err != nil || r.URL.ForceQuery {
		writeProblem(w, http.StatusBadRequest, "invalid_query", "Invalid query parameter")
		return q, false
	}
	return q, true
}

var errHistoryQuery = errors.New("invalid history query")

func (q *historyQuery) assign(values url.Values, allowed []string) error {
	for key, all := range values {
		if len(all) != 1 || all[0] == "" || !slices.Contains(allowed, key) {
			return errHistoryQuery
		}
		value := all[0]
		switch key {
		case "pair":
			if !utf8.ValidString(value) || strings.ContainsRune(value, 0) {
				return errHistoryQuery
			}
			q.pair = value
		case "path", "after":
			if scan.ValidateRelativePath(value) != nil {
				return errHistoryQuery
			}
			if key == "path" {
				q.path = value
			} else {
				q.after = value
			}
		case "kind":
			if value != "operation" {
				return errHistoryQuery
			}
			q.kind = value
		case "limit", "before", "generation":
			if strings.Trim(value, "0123456789") != "" {
				return errHistoryQuery
			}
			number, err := strconv.ParseInt(value, 10, 64)
			if err != nil || (key != "generation" && number == 0) || (key == "limit" && number > 500) {
				return errHistoryQuery
			}
			switch key {
			case "limit":
				q.limit = int(number)
			case "before":
				q.before = number
			case "generation":
				q.generation = number
			}
		}
	}
	return nil
}

type idPage[T any] struct {
	Items      []T   `json:"items"`
	NextBefore int64 `json:"next_before,omitempty"`
}

func readPage[T, C any](start C, limit int, load func(C, int) ([]T, error), cursor func(T) C) ([]T, C, error) {
	var next C
	items, err := load(start, limit)
	if err != nil || len(items) < limit {
		return items, next, err
	}
	last := cursor(items[len(items)-1])
	following, err := load(last, 1)
	if len(following) > 0 {
		next = last
	}
	return items, next, err
}

func (a *API) events(w http.ResponseWriter, r *http.Request) {
	q, ok := parseHistoryQuery(w, r, "pair", "before", "limit", "kind")
	if !ok {
		return
	}
	load := a.backend.Store.History
	if q.kind == "operation" {
		load = a.backend.Store.OperationHistory
	}
	writeEvents(w, q, func(before int64, limit int) ([]state.Event, error) {
		return load(r.Context(), q.pair, before, limit)
	})
}

func (a *API) fileHistory(w http.ResponseWriter, r *http.Request) {
	q, ok := parseHistoryQuery(w, r, "path", "before", "limit")
	if !ok {
		return
	}
	writeEvents(w, q, func(before int64, limit int) ([]state.Event, error) {
		return a.backend.Store.FileHistory(r.Context(), r.PathValue("id"), q.path, before, limit)
	})
}

func writeEvents(w http.ResponseWriter, q historyQuery, load func(int64, int) ([]state.Event, error)) {
	events, next, err := readPage(q.before, q.limit, load, func(event state.Event) int64 { return event.ID })
	if err != nil {
		writeOperationProblem(w, err)
		return
	}
	writeJSON(w, http.StatusOK, idPage[state.Event]{Items: events, NextBefore: next})
}

func (a *API) metrics(w http.ResponseWriter, r *http.Request) {
	q, ok := parseHistoryQuery(w, r, "pair")
	if !ok {
		return
	}
	items, err := a.backend.Store.Metrics(r.Context(), q.pair)
	if err != nil {
		writeOperationProblem(w, err)
		return
	}
	writeJSON(w, http.StatusOK, items)
}

func (a *API) pairFiles(w http.ResponseWriter, r *http.Request) {
	q, ok := parseHistoryQuery(w, r, "after", "generation", "limit")
	if !ok {
		return
	}
	pair := r.PathValue("id")
	if q.generation == 0 {
		if _, err := a.backend.Manager.Status(pair); err != nil {
			writeOperationProblem(w, err)
			return
		}
	}
	files, next, err := readPage(q.after, q.limit, func(after string, limit int) ([]state.PairFile, error) {
		return a.backend.Store.PairFiles(r.Context(), pair, q.generation, after, limit)
	}, func(file state.PairFile) string { return file.Path })
	if errors.Is(err, state.ErrUnknownGeneration) {
		writeProblem(w, http.StatusNotFound, "unknown_generation", "Pair generation not found")
		return
	}
	if err != nil {
		writeOperationProblem(w, err)
		return
	}
	page := struct {
		Items     []state.PairFile `json:"items"`
		NextAfter string           `json:"next_after,omitempty"`
	}{Items: files, NextAfter: next}
	writeJSON(w, http.StatusOK, page)
}

func (a *API) conflicts(w http.ResponseWriter, r *http.Request) {
	pair := r.PathValue("id")
	allowed := []string{"before", "limit"}
	if pair == "" {
		allowed = append(allowed, "pair")
	}
	q, ok := parseHistoryQuery(w, r, allowed...)
	if !ok {
		return
	}
	if pair == "" {
		pair = q.pair
	}
	items, next, err := readPage(q.before, q.limit, func(before int64, limit int) ([]state.ConflictHistory, error) {
		return a.backend.Store.Conflicts(r.Context(), pair, before, limit)
	}, func(conflict state.ConflictHistory) int64 { return conflict.ID })
	if err != nil {
		writeOperationProblem(w, err)
		return
	}
	writeJSON(w, http.StatusOK, idPage[state.ConflictHistory]{Items: items, NextBefore: next})
}

func writeConflictResponse(w http.ResponseWriter, data any, err error) {
	if errors.Is(err, state.ErrUnknownConflict) {
		writeProblem(w, http.StatusNotFound, "unknown_conflict", "Conflict not found")
		return
	}
	if err != nil {
		writeOperationProblem(w, err)
		return
	}
	writeJSON(w, http.StatusOK, data)
}

func (a *API) conflict(w http.ResponseWriter, r *http.Request) {
	data, err := a.backend.Store.Conflict(r.Context(), r.PathValue("id"))
	writeConflictResponse(w, data, err)
}

func (a *API) conflictDiff(w http.ResponseWriter, r *http.Request) {
	data, err := a.backend.Store.ConflictDiff(r.Context(), r.PathValue("id"))
	writeConflictResponse(w, data, err)
}

func (a *API) reviewConflict(w http.ResponseWriter, r *http.Request) {
	if !readJSON(w, r, new(struct{}), true) {
		return
	}
	err := a.backend.Store.ReviewConflict(r.Context(), r.PathValue("id"))
	writeConflictResponse(w, struct {
		Reviewed bool `json:"reviewed"`
	}{true}, err)
}

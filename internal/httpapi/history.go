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

func (a *API) events(w http.ResponseWriter, r *http.Request) {
	q, ok := parseHistoryQuery(w, r, "pair", "before", "limit", "kind")
	if !ok {
		return
	}
	load := a.backend.Store.History
	if q.kind == "operation" {
		load = a.backend.Store.OperationHistory
	}
	events, err := load(r.Context(), q.pair, q.before, q.limit)
	writeEvents(w, events, err, q.limit)
}

func (a *API) fileHistory(w http.ResponseWriter, r *http.Request) {
	q, ok := parseHistoryQuery(w, r, "path", "before", "limit")
	if !ok {
		return
	}
	events, err := a.backend.Store.FileHistory(r.Context(), r.PathValue("id"), q.path, q.before, q.limit)
	writeEvents(w, events, err, q.limit)
}

func writeEvents(w http.ResponseWriter, events []state.Event, err error, limit int) {
	if err != nil {
		writeOperationProblem(w, err)
		return
	}
	page := idPage[state.Event]{Items: events}
	if len(events) == limit {
		page.NextBefore = events[len(events)-1].ID
	}
	writeJSON(w, http.StatusOK, page)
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
	files, err := a.backend.Store.PairFiles(r.Context(), pair, q.generation, q.after, q.limit)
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
	}{Items: files}
	if len(files) == q.limit {
		page.NextAfter = files[len(files)-1].Path
	}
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
	items, err := a.backend.Store.Conflicts(r.Context(), pair, q.before, q.limit)
	if err != nil {
		writeOperationProblem(w, err)
		return
	}
	page := idPage[state.ConflictHistory]{Items: items}
	if len(items) == q.limit {
		page.NextBefore = items[len(items)-1].ID
	}
	writeJSON(w, http.StatusOK, page)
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

package scan

import (
	"errors"
	"path"
	"strings"
)

// Filter matches portable, slash-separated paths. A matching ancestor excludes
// its entire subtree. The zero value only excludes Irisync's managed names.
type Filter struct{ patterns [][]string }

func NewFilter(patterns []string) (Filter, error) {
	var filter Filter
	for _, pattern := range patterns {
		parts := strings.Split(pattern, "/")
		for _, part := range parts {
			if part == "" || part == "." || part == ".." {
				return Filter{}, errors.New("invalid relative exclusion pattern")
			}
			if _, err := path.Match(part, ""); err != nil {
				return Filter{}, err
			}
		}
		filter.patterns = append(filter.patterns, parts)
	}
	return filter, nil
}

func (f Filter) Excludes(relative string) bool {
	if relative == "" {
		return false
	}
	parts := strings.Split(relative, "/")
	for _, part := range parts {
		if IsManagedName(part) {
			return true
		}
	}
	for _, pattern := range f.patterns {
		if matchPrefix(pattern, parts) {
			return true
		}
	}
	return false
}

// Match a prefix so a matching directory excludes descendants too. Reuse
// two rows to keep work bounded when patterns contain multiple ** elements.
func matchPrefix(pattern, parts []string) bool {
	row := make([]bool, len(parts)+1)
	next := make([]bool, len(row))
	row[0] = true
	for _, component := range pattern {
		clear(next)
		if component == "**" {
			next[0] = row[0]
			for n := 1; n < len(next); n++ {
				next[n] = row[n] || next[n-1]
			}
		} else {
			for n, part := range parts {
				if row[n] {
					matched, _ := path.Match(component, part)
					next[n+1] = matched
				}
			}
		}
		row, next = next, row
	}
	for _, matched := range row {
		if matched {
			return true
		}
	}
	return false
}

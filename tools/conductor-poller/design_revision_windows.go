package main

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

const pendingDesignRevisionFile = "pending-design-revision.md"

var errDesignRevisionRequested = errors.New("implementation requested design revision")

func writeDesignRevision(dir, approved, proposed string) error {
	markdown := strings.TrimSpace(strings.ReplaceAll(proposed, "\r\n", "\n")) + "\n"
	if !validRevisedDesign(markdown) || strings.TrimSpace(markdown) == strings.TrimSpace(approved) {
		return fmt.Errorf("correction stopped: proposed design is invalid or unchanged")
	}
	target := filepath.Join(dir, pendingDesignRevisionFile)
	tmp := target + ".tmp"
	if err := os.WriteFile(tmp, []byte(markdown), 0600); err != nil {
		return err
	}
	return os.Rename(tmp, target)
}

func validRevisedDesign(markdown string) bool {
	return validDesign(markdown) && utf8.ValidString(markdown) &&
		!strings.ContainsRune(markdown, 0) && !dashboardSecrets.MatchString(markdown)
}

// The last attempt's proposal survives a restart or a failed GitHub request.
func (p *poller) reviewPendingDesignRevision(ctx context.Context, item projectIssue) (bool, error) {
	var approved string
	var attempt int
	err := p.db.db.QueryRowContext(ctx, `
		SELECT d.revision, i.attempts
		FROM designs d JOIN implementations i ON i.issue_id = d.issue_id AND i.design_sha = d.revision
		WHERE d.issue_id = ? AND d.approved_sha = d.revision AND i.attempts > 0
			AND i.commit_sha = '' AND i.pr_number = 0`, item.ID).Scan(&approved, &attempt)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !validCommitSHA(approved) {
		return false, fmt.Errorf("invalid approved design revision")
	}
	dir := filepath.Join(p.cfg.DataDir, "implementation", fmt.Sprintf("%d-%s", item.Number, approved), fmt.Sprintf("attempt-%d", attempt))
	raw, err := os.ReadFile(filepath.Join(dir, pendingDesignRevisionFile))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return true, err
	}
	markdown := string(raw)
	if !validRevisedDesign(markdown) {
		return true, fmt.Errorf("invalid pending design revision")
	}
	// The adapter writes this response before the pending marker. Only use
	// a summary that belongs to the validated proposal in that marker.
	response, err := os.ReadFile(filepath.Join(dir, "patch.json"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return true, err
	}
	var edit implementationEdit
	if err == nil && json.Unmarshal(response, &edit) == nil &&
		edit.Status == "design_revision_required" && edit.RevisionSummary != nil &&
		strings.TrimSpace(strings.ReplaceAll(edit.RevisedDesign, "\r\n", "\n")) == strings.TrimSpace(markdown) {
		if err := p.saveDesignSummary(ctx, item.ID, markdown, *edit.RevisionSummary); err != nil {
			return true, err
		}
	}
	branch := fmt.Sprintf("conductor/design/issue-%d", item.Number)
	path := fmt.Sprintf("docs/design/issues/issue-%d.md", item.Number)
	current, err := p.github.readDesignRef(ctx, branch, path)
	if err != nil {
		return true, err
	}
	if !validCommitSHA(current.Head) || !validDesign(current.Markdown) {
		return true, fmt.Errorf("design branch is missing a valid revision")
	}
	if current.Head == approved {
		if strings.TrimSpace(current.Markdown) == strings.TrimSpace(markdown) {
			return true, fmt.Errorf("pending design revision is unchanged")
		}
		if err := p.github.commitDesignRevision(ctx, branch, path, current.Head, markdown); err != nil {
			return true, err
		}
	}
	// A different head means the proposal was published already or a human
	// updated the design. In either case, review the current head.
	if err := p.github.setDesignStatus(ctx, item, "Design Review"); err != nil {
		return true, err
	}
	item.Status = "Design Review"
	return true, p.reviewDesign(ctx, item, branch, path)
}

func (g githubProject) commitDesignRevision(ctx context.Context, branch, path, expectedHead, markdown string) error {
	return g.mutate(ctx, "POST", "graphql", map[string]any{
		"query": `mutation($input:CreateCommitOnBranchInput!){createCommitOnBranch(input:$input){commit{oid}}}`,
		"variables": map[string]any{"input": map[string]any{
			"branch":          map[string]string{"repositoryNameWithOwner": g.cfg.Repository, "branchName": branch},
			"expectedHeadOid": expectedHead,
			"message":         map[string]string{"headline": "Propose revised Conductor issue design"},
			"fileChanges": map[string]any{"additions": []map[string]string{
				{"path": path, "contents": base64.StdEncoding.EncodeToString([]byte(markdown))},
			}},
		}},
	})
}

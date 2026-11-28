package main

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"
)

type pullDetails struct {
	implementationPR
	Merged    bool
	Mergeable *bool
	Draft     bool
	User      githubIdentity
	MergedBy  struct {
		ID          int64
		Login, Type string
	} `json:"merged_by"`
}

type humanReview struct {
	ID          int64
	State       string
	Body        string
	CommitID    string    `json:"commit_id"`
	SubmittedAt time.Time `json:"submitted_at"`
	URL         string    `json:"html_url"`
	User        githubIdentity
}

func (g githubProject) pullDetails(ctx context.Context, number int, branch string) (pullDetails, error) {
	var pr pullDetails
	err := g.getJSON(ctx, &pr, fmt.Sprintf("repos/%s/pulls/%d", g.cfg.Repository, number))
	if err != nil {
		return pr, err
	}
	if pr.Number != number || pr.Head.Ref != branch || pr.Base.Ref != "main" ||
		!strings.EqualFold(pr.Head.Repo.FullName, g.cfg.Repository) || !strings.EqualFold(pr.Base.Repo.FullName, g.cfg.Repository) ||
		!validCommitSHA(pr.Head.SHA) || !validCommitSHA(pr.Base.SHA) {
		return pr, fmt.Errorf("PR #%d does not match the recorded Irisync branch and base", number)
	}
	return pr, nil
}

func authorizedHuman(cfg config, id int64, login, userType string) bool {
	actor := githubIdentity{ID: id, Login: login, Type: userType}
	return registeredApprover(cfg, actor) && !actor.sameAccount(githubIdentity{Login: cfg.GitHubLogin})
}

func registeredApprover(cfg config, actor githubIdentity) bool {
	return actor.Type == "User" && actor.ID > 0 && actor.Login != "" && slices.Contains(cfg.DesignApproverIDs, actor.ID)
}

func requestedHumanReview(reviews []humanReview, cfg config, pr pullDetails) humanReview {
	latest := make(map[int64]humanReview)
	for _, review := range reviews {
		if review.CommitID != pr.Head.SHA || !registeredApprover(cfg, review.User) || review.User.sameAccount(pr.User) {
			continue
		}
		switch review.State {
		case "CHANGES_REQUESTED", "APPROVED", "DISMISSED":
			if review.ID > latest[review.User.ID].ID {
				latest[review.User.ID] = review
			}
		}
	}
	var request humanReview
	for _, review := range latest {
		if review.State == "CHANGES_REQUESTED" && review.ID > request.ID {
			request = review
		}
	}
	return request
}

func (g githubProject) humanRequest(ctx context.Context, pr pullDetails) (humanReview, error) {
	pull := fmt.Sprintf("repos/%s/pulls/%d", g.cfg.Repository, pr.Number)
	reviews, err := g.pullReviews(ctx, pull)
	if err != nil {
		return humanReview{}, err
	}
	request := requestedHumanReview(reviews, g.cfg, pr)
	if request.ID == 0 {
		return request, nil
	}
	var inlinePages [][]struct {
		Body, Path string
		User       struct{ ID int64 }
	}
	if err := g.getJSON(ctx, &inlinePages, fmt.Sprintf("%s/reviews/%d/comments?per_page=100", pull, request.ID), "--paginate", "--slurp"); err != nil {
		return humanReview{}, err
	}
	var body strings.Builder
	body.WriteString(boundedReviewText(request.Body))
	for _, comment := range slices.Concat(inlinePages...) {
		if comment.User.ID == request.User.ID && body.Len() < 12<<10 {
			fmt.Fprintf(&body, "\n\n%s\n%s", comment.Path, boundedReviewText(comment.Body))
		}
	}
	request.Body = strings.TrimSpace(body.String())
	return request, nil
}

func (g githubProject) hasChangeRequest(ctx context.Context, pr pullDetails) (bool, error) {
	reviews, err := g.pullReviews(ctx, fmt.Sprintf("repos/%s/pulls/%d", g.cfg.Repository, pr.Number))
	return requestedHumanReview(reviews, g.cfg, pr).ID != 0, err
}

func (g githubProject) pullReviews(ctx context.Context, pull string) ([]humanReview, error) {
	var pages [][]humanReview
	if err := g.getJSON(ctx, &pages, pull+"/reviews?per_page=100", "--paginate", "--slurp"); err != nil {
		return nil, err
	}
	return slices.Concat(pages...), nil
}

type prCheck struct {
	Name, Status, Conclusion string
	App                      struct {
		ID   int64
		Slug string
	}
}

type reviewCICheck struct {
	Name       string `json:"name"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
}

func reviewCIEvidence(checks []prCheck) []reviewCICheck {
	evidence := make([]reviewCICheck, 0, 3)
	for _, check := range checks {
		if check.App.ID != 15368 || check.App.Slug != "github-actions" {
			continue
		}
		switch check.Name {
		case "Conductor smoke (Windows)", "Irisync Go (windows-2025)", "Irisync Go (ubuntu-latest)":
			evidence = append(evidence, reviewCICheck{Name: check.Name, Status: check.Status, Conclusion: check.Conclusion})
		}
	}
	return evidence
}

func successfulWindowsCheck(checks []prCheck) bool {
	for _, check := range checks {
		if check.Name == "Conductor smoke (Windows)" && check.App.ID == 15368 && check.App.Slug == "github-actions" {
			return check.Status == "completed" && check.Conclusion == "success"
		}
	}
	return false
}

func (g githubProject) windowsCheck(ctx context.Context, head string) (bool, error) {
	checks, err := g.reviewChecks(ctx, head, "&check_name=Conductor+smoke+%28Windows%29")
	return successfulWindowsCheck(checks), err
}

func (g githubProject) reviewChecks(ctx context.Context, head, filter string) ([]prCheck, error) {
	var pages []struct {
		CheckRuns []prCheck `json:"check_runs"`
	}
	path := fmt.Sprintf("repos/%s/commits/%s/check-runs?filter=latest&per_page=100%s", g.cfg.Repository, head, filter)
	if err := g.getJSON(ctx, &pages, path, "--paginate", "--slurp"); err != nil {
		return nil, err
	}
	var checks []prCheck
	for _, page := range pages {
		checks = append(checks, page.CheckRuns...)
	}
	return checks, nil
}

func (g githubProject) publishReview(ctx context.Context, pr pullDetails, verdict reviewVerdict) error {
	marker := "<!-- irisync-review:" + pr.Head.SHA + ":" + pr.Base.SHA + " -->"
	body := "独立したCodexレビューで修正が必要な指摘はありませんでした。"
	if !verdict.Approved {
		body = "独立したCodexレビューで修正が必要な指摘がありました。"
	}
	text := strings.ReplaceAll(strings.TrimSpace(verdict.Feedback), "@", "＠")
	if text != "" {
		body = text + "\n\n" + body
	}
	parts := splitCommentText(body)
	comments, err := g.comments(ctx, pr.Number)
	if err != nil {
		return err
	}
	for i, part := range parts {
		partMarker := marker
		if i > 0 {
			partMarker = fmt.Sprintf("<!-- irisync-review:%s:%s:part-%d -->", pr.Head.SHA, pr.Base.SHA, i+1)
		}
		payload := map[string]string{"body": partMarker + "\n" + part}
		if i == len(parts)-1 {
			payload["body"] += "\n\n対象コミット " + pr.Head.SHA
		}
		found := false
		for _, comment := range comments {
			if strings.EqualFold(comment.User.Login, g.cfg.GitHubLogin) && strings.HasPrefix(comment.Body, partMarker+"\n") {
				found = true
				if comment.Body != payload["body"] {
					if err := g.mutate(ctx, "PATCH", fmt.Sprintf("repos/%s/issues/comments/%d", g.cfg.Repository, comment.ID), payload); err != nil {
						return err
					}
				}
				break
			}
		}
		if !found {
			if err := g.mutate(ctx, "POST", fmt.Sprintf("repos/%s/issues/%d/comments", g.cfg.Repository, pr.Number), payload); err != nil {
				return err
			}
		}
	}
	return nil
}

func boundedReviewText(input string) string {
	const limit = 6 << 10
	if len(input) > limit {
		input = input[:limit]
	}
	return strings.ToValidUTF8(input, "")
}

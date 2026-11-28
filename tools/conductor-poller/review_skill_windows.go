package main

import (
	"context"
	"fmt"
	"strings"
)

const implementationReviewSchema = `{
  "type":"object",
  "properties":{
    "criteria":{"type":"array","items":{"type":"object","properties":{
      "criterion":{"type":"string"},"status":{"type":"string","enum":["met","unmet","unverified","post_publish"]},"evidence":{"type":"string"}
    },"required":["criterion","status","evidence"],"additionalProperties":false}},
    "findings":{"type":"array","items":{"type":"object","properties":{
      "location":{"type":"string"},"problem":{"type":"string"},"fix":{"type":"string"}
    },"required":["location","problem","fix"],"additionalProperties":false}}
  },
  "required":["criteria","findings"],
  "additionalProperties":false
}`

type reviewCriterion struct {
	Criterion string `json:"criterion"`
	Status    string `json:"status"`
	Evidence  string `json:"evidence"`
}

type reviewFinding struct {
	Location string `json:"location"`
	Problem  string `json:"problem"`
	Fix      string `json:"fix"`
}

type reviewOutput struct {
	Criteria []reviewCriterion `json:"criteria"`
	Findings []reviewFinding   `json:"findings"`
}

func (r reviewOutput) verdict() (reviewVerdict, error) {
	if r.Criteria == nil || r.Findings == nil {
		return reviewVerdict{}, fmt.Errorf("review did not return criteria and findings")
	}
	var text strings.Builder
	for i, finding := range r.Findings {
		if strings.TrimSpace(finding.Location) == "" || strings.TrimSpace(finding.Problem) == "" || strings.TrimSpace(finding.Fix) == "" {
			return reviewVerdict{}, fmt.Errorf("review finding %d lacks a location, problem, or fix", i+1)
		}
		fmt.Fprintf(&text, "%d. %s — %s\n   修正方法 %s\n", i+1, finding.Location, finding.Problem, finding.Fix)
	}
	if len(r.Findings) == 0 {
		text.WriteString("修正必須の指摘はありません。\n")
	}
	if len(r.Criteria) != 0 {
		text.WriteString("\n受け入れ基準の確認\n")
	}
	for _, criterion := range r.Criteria {
		status, ok := reviewCriterionLabels[criterion.Status]
		if !ok || strings.TrimSpace(criterion.Criterion) == "" || strings.TrimSpace(criterion.Evidence) == "" {
			return reviewVerdict{}, fmt.Errorf("review criterion lacks valid status, description, or evidence")
		}
		if criterion.Status == "unmet" && len(r.Findings) == 0 {
			return reviewVerdict{}, fmt.Errorf("review reported an unmet criterion without a finding")
		}
		fmt.Fprintf(&text, "- [%s] %s — %s\n", status, criterion.Criterion, criterion.Evidence)
	}
	return reviewVerdict{
		Approved: len(r.Findings) == 0,
		Feedback: strings.TrimSpace(dashboardSecrets.ReplaceAllString(text.String(), "[redacted]")),
	}, nil
}

var reviewCriterionLabels = map[string]string{
	"met": "満たす", "unmet": "未達", "unverified": "確認材料不足", "post_publish": "公開後に確認",
}

func (g githubProject) reviewIssueRequirements(ctx context.Context, item projectIssue) (string, error) {
	var issue designIssue
	path := fmt.Sprintf("repos/%s/issues/%d", g.cfg.Repository, item.Number)
	if err := g.getJSON(ctx, &issue, path); err != nil {
		return "", err
	}
	if issue.NodeID != item.ID || strings.TrimSpace(issue.Title) == "" {
		return "", fmt.Errorf("could not verify the Issue for code review")
	}
	return dashboardSecrets.ReplaceAllString(issue.Title+"\n\n"+issue.Body, "[redacted]"), nil
}

type implementationIssueComment struct {
	ID   int64  `json:"id"`
	Body string `json:"body"`
}

func (g githubProject) loadImplementationIssue(ctx context.Context, item projectIssue, job *implementationManifest) error {
	requirements, err := g.reviewIssueRequirements(ctx, item)
	if err != nil {
		return err
	}
	comments, err := g.comments(ctx, item.Number)
	if err != nil {
		return fmt.Errorf("read implementation Issue #%d discussion: %w", item.Number, err)
	}
	job.IssueRequirements = requirements
	job.IssueDiscussion = implementationIssueDiscussion(comments, g.cfg.GitHubLogin)
	return nil
}

func implementationIssueDiscussion(comments []designComment, automationLogin string) []implementationIssueComment {
	const maxBytes = 24 << 10
	discussion := []implementationIssueComment{}
	var used int
	// GitHub returns Issue comments in ascending ID order. Keep the newest
	// human discussion first when it exceeds the input budget.
	for i := len(comments) - 1; i >= 0 && used < maxBytes; i-- {
		comment := comments[i]
		if comment.User.Type != "User" {
			continue
		}
		body := strings.TrimSpace(dashboardSecrets.ReplaceAllString(comment.Body, "[redacted]"))
		if command, note, ok := strings.Cut(body, designApprovalNoteSeparator); ok &&
			strings.HasPrefix(command, designApprovalCommand+" ") && validCommitSHA(strings.TrimPrefix(command, designApprovalCommand+" ")) {
			body = strings.TrimSpace(note)
		} else if body == designApprovalCommand || strings.HasPrefix(body, designApprovalCommand+" ") {
			continue
		}
		if body == "" {
			continue
		}
		if strings.EqualFold(comment.User.Login, automationLogin) &&
			(strings.HasPrefix(body, "<!-- irisync-design:") ||
				(strings.HasPrefix(body, "第") && strings.Contains(body, "版の設計承認をお願いします。") &&
					strings.HasSuffix(strings.SplitN(body, "\n", 2)[0], "版の設計承認をお願いします。"))) {
			continue
		}
		body = boundedReviewText(body)
		if used+len(body) > maxBytes {
			break
		}
		discussion = append(discussion, implementationIssueComment{ID: comment.ID, Body: body})
		used += len(body)
	}
	return discussion
}

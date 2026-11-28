package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

type designSummary struct {
	Overview      string   `json:"overview"`
	OpenQuestions []string `json:"open_questions"`
}

func (s designSummary) valid() bool {
	if strings.TrimSpace(s.Overview) == "" || len(s.Overview) > 1800 ||
		s.OpenQuestions == nil || len(s.OpenQuestions) > 12 {
		return false
	}
	for _, question := range s.OpenQuestions {
		if strings.TrimSpace(question) == "" || len(question) > 600 {
			return false
		}
	}
	return true
}

func designMarkdownHash(markdown string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(markdown)))
}

func (p *poller) saveDesignSummary(ctx context.Context, issueID, markdown string, summary designSummary) error {
	if !summary.valid() {
		return fmt.Errorf("invalid design summary")
	}
	data, err := json.Marshal(summary)
	if err != nil {
		return err
	}
	_, err = p.db.db.ExecContext(ctx, `INSERT INTO design_summaries(issue_id, markdown_hash, summary_json)
		VALUES (?, ?, ?) ON CONFLICT(issue_id, markdown_hash) DO UPDATE SET summary_json = excluded.summary_json`,
		issueID, designMarkdownHash(markdown), string(data))
	return err
}

func (p *poller) loadDesignSummary(ctx context.Context, issueID, markdown string) (designSummary, error) {
	var data string
	err := p.db.db.QueryRowContext(ctx, `SELECT summary_json FROM design_summaries WHERE issue_id = ? AND markdown_hash = ?`,
		issueID, designMarkdownHash(markdown)).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return designSummary{}, nil
	}
	if err != nil {
		return designSummary{}, err
	}
	var summary designSummary
	err = json.Unmarshal([]byte(data), &summary)
	return summary, err
}

var designSummaryEscape = strings.NewReplacer("\\", "\\\\", "`", "\\`", "~", "\\~", "<", "&lt;", "@", "＠")

func designSummaryLine(input string) string {
	input = dashboardSecrets.ReplaceAllString(input, "[redacted]")
	return designSummaryEscape.Replace(strings.Join(strings.Fields(input), " "))
}

func designSummaryComment(summary designSummary, request, sha string) string {
	var body strings.Builder
	fmt.Fprintf(&body, "<!-- irisync-design:%s:summary -->\n\n**設計ステータス** 承認待ち\n\n", sha)
	if summary.valid() {
		fmt.Fprintf(&body, "**概要** %s\n\n**未確定事項**\n", designSummaryLine(summary.Overview))
		if len(summary.OpenQuestions) == 0 {
			body.WriteString("\nなし")
		} else {
			body.WriteString("\n")
			for _, question := range summary.OpenQuestions {
				fmt.Fprintf(&body, "- %s\n", designSummaryLine(question))
			}
		}
	} else {
		body.WriteString("概要と未確定事項は、下のリンクから設計書を確認してください。")
	}
	return strings.TrimRight(body.String(), "\n") + designRequestSeparator + request
}

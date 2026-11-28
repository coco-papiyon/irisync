package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestWriteDesignRevision(t *testing.T) {
	dir := t.TempDir()
	const approved = "# Design\n\nOriginal.\n"
	for _, bad := range []string{approved, "not a design", "# Design\n\nghs_" + strings.Repeat("x", 24)} {
		if err := writeDesignRevision(dir, approved, bad); err == nil {
			t.Fatal("accepted an unchanged, invalid, or sensitive revision")
		}
	}
	path := filepath.Join(dir, pendingDesignRevisionFile)
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("invalid proposal left a revision: %v", err)
	}
	if err := writeDesignRevision(dir, approved, "# Design\r\n\r\nRevised.\r\n"); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != "# Design\n\nRevised.\n" {
		t.Fatalf("pending design was not saved as normalized Markdown: %v", err)
	}
}

func TestDesignCommentPostsOnlySummaryAndPreservesApproval(t *testing.T) {
	sha := strings.Repeat("a", 40)
	cfg := config{GitHubLogin: "automation", DesignApproverIDs: []int64{1}}
	p := poller{cfg: cfg}
	path := "docs/design/issues/issue-29.md"
	request := p.requestBody(path, sha, 1)
	summary := designSummary{Overview: "新規ファイルを転送する。", OpenQuestions: []string{"再試行の上限"}}
	body := designSummaryComment(summary, request, sha)
	if !strings.Contains(body, "**設計ステータス** 承認待ち") ||
		!strings.Contains(body, "**概要** 新規ファイルを転送する。") ||
		!strings.Contains(body, "**未確定事項**\n\n- 再試行の上限") ||
		!strings.HasSuffix(body, designRequestSeparator+request) {
		t.Fatal("comment omitted the summary or approval request")
	}
	now := time.Now().UTC()
	posted := designComment{ID: 10, Body: body}
	posted.User.Login, posted.User.ID = "automation", 2
	approval := designComment{ID: 11, Body: "/approve-design", CreatedAt: now, UpdatedAt: now}
	approval.User.Login, approval.User.ID, approval.User.Type = "human", 1, "User"
	if got := findApproval([]designComment{posted, approval}, cfg, request, sha); got.ID != 11 {
		t.Fatal("new request did not accept valid approval")
	}
	if got := dashboardDesignRequest(cfg, []designComment{posted}, path, sha); got.ID != 10 {
		t.Fatal("dashboard did not recognize request")
	}
	if matchesDesignRequest(posted, cfg, request, strings.Repeat("b", 40)) {
		t.Fatal("accepted another revision")
	}
}

func TestDesignSummaryFollowsTheExactDesignContent(t *testing.T) {
	ctx := context.Background()
	db, closeState, err := openState(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer closeState()
	p := poller{db: db}
	const design = "# 設計全文\n\n内部の詳細手順\n"
	summary := designSummary{Overview: "転送を検証する。", OpenQuestions: []string{}}
	if err := p.saveDesignSummary(ctx, "issue", design, summary); err != nil {
		t.Fatal(err)
	}
	saved, err := p.loadDesignSummary(ctx, "issue", design)
	if err != nil || !saved.valid() {
		t.Fatalf("could not reload summary: %v", err)
	}
	comment := designSummaryComment(saved, "承認してください。", strings.Repeat("a", 40))
	if strings.Contains(comment, "内部の詳細手順") || !strings.Contains(comment, "**未確定事項**\n\nなし") {
		t.Fatal("comment included the full design or did not report an empty list")
	}
	missing, err := p.loadDesignSummary(ctx, "issue", design+"人間の編集\n")
	if err != nil || missing.valid() {
		t.Fatalf("a changed design inherited the previous summary: %v", err)
	}
}

func TestDesignSkillReceivesIssueAndReferenceDocuments(t *testing.T) {
	secret := "ghs_" + strings.Repeat("x", 24)
	item := projectIssue{Number: 30, Repository: "irisync/repo"}
	issue := designIssue{Title: "設定を検証する", Body: "受け入れ基準: 空のペア ID を拒否する。 " + secret}
	data, err := designSkillInput(item, issue, map[string]string{"docs/design/basic-design.md": "重複を拒否する"})
	if err != nil {
		t.Fatal(err)
	}
	prompt, input, ok := strings.Cut(string(data), "\n\n入力データ（JSON）\n")
	if !ok || !strings.HasPrefix(prompt, irisyncDesignSkill) {
		t.Fatal("design skill was not supplied to the adapter")
	}
	var payload struct {
		Issue struct {
			Number           int
			URL, Title, Body string
		}
		Documents map[string]string `json:"repository_documents"`
	}
	if err := json.Unmarshal([]byte(input), &payload); err != nil || payload.Issue.Number != 30 ||
		payload.Issue.URL != "https://github.com/irisync/repo/issues/30" || payload.Issue.Title != issue.Title ||
		!strings.Contains(payload.Issue.Body, "空のペア ID") || strings.Contains(payload.Issue.Body, secret) ||
		payload.Documents["docs/design/basic-design.md"] != "重複を拒否する" {
		t.Fatalf("unexpected design input: %+v (%v)", payload, err)
	}
}

func TestDesignApprovalRequiresCurrentRequestAndAuthorizedUser(t *testing.T) {
	now := time.Now().UTC()
	comment := func(id, user int64, login, body string) designComment {
		c := designComment{ID: id, Body: body, CreatedAt: now, UpdatedAt: now}
		c.User.ID, c.User.Login, c.User.Type = user, login, "User"
		return c
	}
	sha := strings.Repeat("a", 40)
	other := strings.Repeat("b", 40)
	cfg := config{GitHubLogin: "automation", DesignApproverIDs: []int64{1, 2}}
	p := poller{cfg: cfg}
	path := "docs/design/issues/issue-29.md"
	request := comment(10, 2, "automation", p.requestBody(path, sha, 1))
	earlier := comment(9, 1, "owner", "/approve-design")
	wrongUser := comment(11, 3, "outsider", "/approve-design")
	oldRevision := comment(12, 1, "owner", "/approve-design "+other)
	edited := comment(13, 1, "owner", "/approve-design")
	edited.UpdatedAt = now.Add(time.Second)
	selfApproval := comment(14, 2, "automation", "/approve-design")
	shortSHA := comment(15, 1, "owner", "/approve-design "+sha[:7])
	renamedAuthor := comment(16, 2, "renamed-automation", "/approve-design")
	if result := findApproval([]designComment{request, earlier, wrongUser, oldRevision, edited, selfApproval, shortSHA, renamedAuthor}, cfg, request.Body, sha); result.ID != 0 {
		t.Fatalf("accepted invalid approval: %d", result.ID)
	}
	valid := comment(17, 1, "owner", "/approve-design")
	if result := findApproval([]designComment{valid, request}, cfg, request.Body, sha); result.ID != valid.ID {
		t.Fatalf("did not accept valid approval: %d", result.ID)
	}
	withNote := comment(17, 1, "owner", "/approve-design "+sha+designApprovalNoteSeparator+"実装時は境界値を確認してください。")
	if result := findApproval([]designComment{withNote, request}, cfg, request.Body, sha); result.ID != withNote.ID {
		t.Fatal("did not accept a dashboard approval with a comment")
	}
	withNote.Body = "/approve-design " + other + designApprovalNoteSeparator + "/approve-design " + sha
	if result := findApproval([]designComment{withNote, request}, cfg, request.Body, sha); result.ID != 0 {
		t.Fatal("accepted a different design SHA from the comment body")
	}
	newRequest := comment(18, 2, "automation", p.requestBody(path, sha, 2))
	if result := findApproval([]designComment{request, valid, newRequest}, cfg, newRequest.Body, sha); result.ID != 0 {
		t.Fatalf("reused approval from prior review: %d", result.ID)
	}
	newRevision := p.requestBody(path, other, 2)
	if result := findApproval([]designComment{request, valid}, cfg, newRevision, other); result.ID != 0 {
		t.Fatalf("accepted approval for another design: %d", result.ID)
	}

	legacyRequest := request
	legacyRequest.Body += " " + sha
	legacyApproval := comment(19, 1, "owner", "/approve-design "+sha)
	for _, approval := range []designComment{valid, legacyApproval} {
		if result := findApproval([]designComment{legacyRequest, approval}, cfg, request.Body, sha); result.ID != approval.ID {
			t.Fatalf("did not accept approval %d for existing request: got %d", approval.ID, result.ID)
		}
	}
	bot := valid
	bot.User.Type = "Bot"
	if result := findApproval([]designComment{request, bot}, cfg, request.Body, sha); result.ID != 0 {
		t.Fatalf("a bot was treated as a human approver: %d", result.ID)
	}
}

func TestDesignRevisionClearsSavedApproval(t *testing.T) {
	ctx := context.Background()
	db, closeDB, err := openState(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer closeDB()
	p := poller{db: db}
	if _, err := db.db.Exec("INSERT INTO designs(issue_id) VALUES ('issue')"); err != nil {
		t.Fatal(err)
	}
	sha := strings.Repeat("a", 40)
	if version, err := p.storeRevision(ctx, "issue", sha); err != nil || version != 1 {
		t.Fatalf("initial revision: version=%d err=%v", version, err)
	}
	if err := p.saveApproval(ctx, "issue", sha, designComment{ID: 7}); err != nil {
		t.Fatal(err)
	}
	if version, err := p.storeRevision(ctx, "issue", strings.Repeat("b", 40)); err != nil || version != 2 {
		t.Fatalf("changed revision: version=%d err=%v", version, err)
	}
	var approvedSHA string
	var approvalID int64
	if err := db.db.QueryRow("SELECT approved_sha, approval_comment_id FROM designs WHERE issue_id = 'issue'").Scan(&approvedSHA, &approvalID); err != nil || approvedSHA != "" || approvalID != 0 {
		t.Fatalf("stale approval remains: sha=%q id=%d err=%v", approvedSHA, approvalID, err)
	}
}

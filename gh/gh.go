package gh

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/expr-lang/expr"
	"github.com/fatih/color"
	"github.com/google/go-github/v71/github"
	"github.com/k1LoW/gh-triage/profile"
	"github.com/k1LoW/go-github-client/v71/factory"
	"github.com/pkg/browser"
	"github.com/samber/lo"
	"github.com/savioxavier/termlink"
	"github.com/shurcooL/githubv4"
	"golang.org/x/sync/errgroup"
)

const (
	notificationsPerPage = 50 // GET /notifications accepts at most 50 per page
	graphQLBatchSize     = 25
	timelineItemsLimit   = 10
	apiConcurrency       = 8
)

type Client struct {
	config   *profile.Profile
	client   *github.Client
	v4Client *githubv4.Client
	w        io.Writer
	verbose  bool
	openURL  func(string) error
	mu       sync.Mutex
	me       string
}

var (
	titleC  = color.New(color.FgWhite)
	numberC = color.RGB(128, 128, 128)
	openC   = color.RGB(31, 136, 61)
	mergedC = color.RGB(130, 80, 223)
	closedC = color.RGB(207, 34, 46)
	draftC  = color.RGB(89, 99, 110)

	passedC     = color.RGB(31, 136, 61)
	inProgressC = color.RGB(219, 171, 10)
	failedC     = color.RGB(207, 34, 46)
)

// checkSuiteTitleRe parses titles of ci_activity notifications such as
// "CI workflow run failed for main branch".
var checkSuiteTitleRe = regexp.MustCompile(`^(.+) workflow run (\S+) for (.+) branch$`)

// discussionQuery is the GraphQL query for fetching a discussion.
type discussionQuery struct {
	Repository struct {
		Discussion struct {
			Title      string
			URL        string
			Closed     bool
			Locked     bool
			Number     int
			IsAnswered bool
			Author     struct {
				Login string
			}
			Labels struct {
				Nodes []struct {
					Name string
				}
			} `graphql:"labels(first: 100)"`
		} `graphql:"discussion(number: $number)"`
	} `graphql:"repository(owner: $owner, name: $repo)"`
}

type item struct {
	n           *github.Notification
	m           map[string]any
	subjectType string
	title       string
	owner       string
	repo        string
	number      int
	htmlURL     string
	isMerged    bool
	skip        bool
}

func New(cfg *profile.Profile, w io.Writer, verbose bool) (*Client, error) {
	client, err := factory.NewGithubClient()
	if err != nil {
		return nil, err
	}
	return newClient(cfg, client, w, verbose), nil
}

func newClient(cfg *profile.Profile, client *github.Client, w io.Writer, verbose bool) *Client {
	return &Client{
		config:   cfg,
		client:   client,
		v4Client: githubv4.NewClient(client.Client()),
		w:        w,
		verbose:  verbose,
		openURL:  browser.OpenURL,
	}
}

func (c *Client) Triage(ctx context.Context) error {
	cfg := c.config
	if cfg.Done.Max <= 0 && cfg.Unsubscribe.Max <= 0 && cfg.Read.Max <= 0 && cfg.Open.Max <= 0 && cfg.List.Max <= 0 {
		return nil
	}
	me, err := c.login(ctx)
	if err != nil {
		return err
	}
	notifications, err := c.listNotifications(ctx)
	if err != nil {
		return err
	}
	items := make([]*item, 0, len(notifications))
	for _, n := range notifications {
		if it := newItem(n, me); it != nil {
			items = append(items, it)
		}
	}
	c.enrich(ctx, items, me)
	return c.act(ctx, items)
}

// login returns the authenticated user's login, fetching it only once per Client.
func (c *Client) login(ctx context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.me != "" {
		return c.me, nil
	}
	u, _, err := c.client.Users.Get(ctx, "")
	if err != nil {
		return "", fmt.Errorf("failed to get authenticated user: %w", err)
	}
	c.me = u.GetLogin()
	return c.me, nil
}

// listNotifications fetches every page before any action runs, so that marking
// threads as done or read does not shift the pages being read.
func (c *Client) listNotifications(ctx context.Context) ([]*github.Notification, error) {
	var all []*github.Notification
	for page := 1; ; page++ {
		q := url.Values{}
		q.Set("per_page", strconv.Itoa(notificationsPerPage))
		q.Set("page", strconv.Itoa(page))
		if c.config.IncludeRead {
			q.Set("all", "true")
			q.Set("is_done", "false")
		}
		req, err := c.client.NewRequest(http.MethodGet, "notifications?"+q.Encode(), nil)
		if err != nil {
			return nil, err
		}
		var ns []*github.Notification
		resp, err := c.client.Do(ctx, req, &ns)
		if err != nil {
			return nil, fmt.Errorf("failed to list notifications: %w", err)
		}
		all = append(all, ns...)
		if len(ns) == 0 || resp.NextPage == 0 {
			break
		}
	}
	return all, nil
}

func newItem(n *github.Notification, me string) *item {
	it := &item{
		n:           n,
		subjectType: n.GetSubject().GetType(),
		title:       n.GetSubject().GetTitle(),
		owner:       n.GetRepository().GetOwner().GetLogin(),
		repo:        n.GetRepository().GetName(),
		number:      -1,
	}
	m := map[string]any{
		"me":                     me,
		"title":                  it.title,
		"owner":                  it.owner,
		"repo":                   it.repo,
		"reason":                 n.GetReason(),
		"unread":                 n.GetUnread(),
		"updated_at":             n.GetUpdatedAt().Time,
		"last_read_at":           n.GetLastReadAt().Time,
		"is_issue":               false,
		"is_pull_request":        false,
		"is_discussion":          false,
		"is_release":             false,
		"is_check_suite":         false,
		"number":                 -1,
		"approved":               false,
		"answered":               false,
		"review_states":          []string{},
		"review_decision":        "",
		"my_review":              "",
		"author_is_me":           false,
		"new_comments_by_others": false,
		"new_commenters":         []string{},
		"state":                  "unknown",
		"open":                   false,
		"draft":                  false,
		"merged":                 false,
		"mergeable":              false,
		"mergeable_state":        "unknown",
		"closed":                 false,
		"labels":                 []string{},
		"reviewers":              []string{},
		"review_teams":           []string{},
		"assignees":              []string{},
		"author":                 "",
		"html_url":               "",
		"status_passed":          false,
		"checks_passed":          false,
		"passed":                 false,
		"failed":                 false,
		"in_progress":            false,
		"workflow":               "",
		"branch":                 "",
		"conclusion":             "",
	}
	it.m = m

	switch it.subjectType {
	case "PullRequest", "Issue", "Discussion", "Release":
		u, err := url.Parse(n.GetSubject().GetURL())
		if err != nil || u.Path == "" {
			slog.Warn("Notification has no subject URL, skipping", "type", it.subjectType, "owner", it.owner, "repo", it.repo, "title", it.title)
			return nil
		}
		num, err := strconv.Atoi(path.Base(u.Path))
		if err != nil {
			slog.Warn("Failed to parse number from subject URL, skipping", "url", u.String(), "error", err)
			return nil
		}
		it.number = num
		switch it.subjectType {
		case "PullRequest":
			m["is_pull_request"] = true
		case "Issue":
			m["is_issue"] = true
		case "Discussion":
			m["is_discussion"] = true
		case "Release":
			m["is_release"] = true
		}
		if it.subjectType != "Release" {
			m["number"] = num
		}
	case "CheckSuite":
		m["is_check_suite"] = true
		actionsURL := fmt.Sprintf("https://github.com/%s/%s/actions", it.owner, it.repo)
		if sm := checkSuiteTitleRe.FindStringSubmatch(it.title); sm != nil {
			m["workflow"] = sm[1]
			m["conclusion"] = sm[2]
			m["branch"] = sm[3]
			actionsURL += "?query=" + url.QueryEscape("branch:"+sm[3])
		}
		it.htmlURL = actionsURL
		m["html_url"] = actionsURL
	default:
		slog.Warn("Unknown subject type", "type", it.subjectType, "url", n.GetSubject().GetURL())
		return nil
	}
	return it
}

func (c *Client) enrich(ctx context.Context, items []*item, me string) {
	var batch []*item
	for _, it := range items {
		switch it.subjectType {
		case "PullRequest", "Issue":
			batch = append(batch, it)
		case "Release":
			c.enrichRelease(ctx, it)
		case "Discussion":
			c.enrichDiscussion(ctx, it)
		}
	}
	// Queries run one at a time: GitHub's secondary rate limits count
	// concurrent requests and the server time each query takes.
	stopped := false
	for chunk := range slices.Chunk(batch, graphQLBatchSize) {
		if stopped {
			skipAll(chunk)
			continue
		}
		if err := c.enrichBatchOrSplit(ctx, chunk, me); err != nil {
			slog.Warn("Stopped fetching pull requests and issues; the remaining ones are skipped", "error", err)
			skipAll(chunk)
			stopped = true
		}
	}
}

func skipAll(items []*item) {
	for _, it := range items {
		it.skip = true
	}
}

// enrichBatchOrSplit halves a batch that times out or fails on the server,
// since GitHub may give up on a heavy query, until a single item fails on its
// own and is skipped. It returns an error, without retrying, when GitHub
// rejects the request (for example, by a rate limit).
func (c *Client) enrichBatchOrSplit(ctx context.Context, items []*item, me string) error {
	start := time.Now()
	err := c.enrichBatch(ctx, items, me)
	if c.verbose {
		slog.Info("Fetched pull requests and issues", "count", len(items), "duration", time.Since(start), "error", err)
	}
	var rejected *rejectedError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &rejected) || ctx.Err() != nil:
		return err
	case len(items) > 1:
		half := len(items) / 2
		if err := c.enrichBatchOrSplit(ctx, items[:half], me); err != nil {
			skipAll(items[half:])
			return err
		}
		return c.enrichBatchOrSplit(ctx, items[half:], me)
	}
	slog.Warn("Failed to fetch pull request or issue, skipping", "owner", items[0].owner, "repo", items[0].repo, "number", items[0].number, "error", err)
	items[0].skip = true
	return nil
}

// rejectedError is a 4xx response to a GraphQL request, which retrying or
// splitting the query does not fix.
type rejectedError struct {
	status string
	body   []byte
}

func (e *rejectedError) Error() string {
	return fmt.Sprintf("graphql: %s: %s", e.status, e.body)
}

func (c *Client) enrichRelease(ctx context.Context, it *item) {
	r, _, err := c.client.Repositories.GetRelease(ctx, it.owner, it.repo, int64(it.number))
	if err != nil {
		it.skip = true
		var errResp *github.ErrorResponse
		if errors.As(err, &errResp) && errResp.Response.StatusCode == http.StatusNotFound {
			if c.verbose {
				slog.Warn("Release not found, skipping", "owner", it.owner, "repo", it.repo, "id", it.number)
			}
			return
		}
		slog.Warn("Failed to get release, skipping", "owner", it.owner, "repo", it.repo, "id", it.number, "error", err)
		return
	}
	it.htmlURL = r.GetHTMLURL()
	it.m["html_url"] = r.GetHTMLURL()
}

func (c *Client) enrichDiscussion(ctx context.Context, it *item) {
	var q discussionQuery
	variables := map[string]any{
		"owner":  githubv4.String(it.owner),
		"repo":   githubv4.String(it.repo),
		"number": githubv4.Int(int32(it.number)), //nolint:gosec
	}
	if err := c.v4Client.Query(ctx, &q, variables); err != nil {
		it.skip = true
		if c.verbose {
			slog.Warn("Discussion not found or error fetching, skipping", "owner", it.owner, "repo", it.repo, "number", it.number, "error", err)
		}
		return
	}
	d := q.Repository.Discussion
	m := it.m
	it.htmlURL = d.URL
	m["state"] = lo.Ternary(d.Closed, "closed", "open")
	m["open"] = !d.Closed
	m["closed"] = d.Closed
	m["answered"] = d.IsAnswered
	m["labels"] = lo.Map(d.Labels.Nodes, func(l struct{ Name string }, _ int) string { return l.Name })
	m["author"] = d.Author.Login
	m["author_is_me"] = d.Author.Login == m["me"]
	m["html_url"] = d.URL
}

type gqlActor struct {
	Typename string `json:"__typename"`
	Login    string `json:"login"`
}

func (a *gqlActor) displayLogin() string {
	if a == nil {
		return ""
	}
	if a.Typename == "Bot" && !strings.HasSuffix(a.Login, "[bot]") {
		return a.Login + "[bot]"
	}
	return a.Login
}

type gqlTimelineItem struct {
	Typename  string    `json:"__typename"`
	Author    *gqlActor `json:"author"`
	CreatedAt time.Time `json:"createdAt"`
}

type gqlName struct {
	Name string `json:"name"`
}

type gqlLogin struct {
	Login string `json:"login"`
}

type gqlLabels struct {
	Nodes []gqlName `json:"nodes"`
}

type gqlAssignees struct {
	Nodes []gqlLogin `json:"nodes"`
}

type gqlTimeline struct {
	Nodes []gqlTimelineItem `json:"nodes"`
}

type gqlPullRequest struct {
	URL              string       `json:"url"`
	State            string       `json:"state"`
	IsDraft          bool         `json:"isDraft"`
	Merged           bool         `json:"merged"`
	Closed           bool         `json:"closed"`
	Mergeable        string       `json:"mergeable"`
	MergeStateStatus string       `json:"mergeStateStatus"`
	ReviewDecision   *string      `json:"reviewDecision"`
	Author           *gqlActor    `json:"author"`
	Labels           gqlLabels    `json:"labels"`
	Assignees        gqlAssignees `json:"assignees"`
	ReviewRequests   struct {
		Nodes []struct {
			RequestedReviewer *struct {
				Typename string `json:"__typename"`
				Login    string `json:"login"`
				Name     string `json:"name"`
			} `json:"requestedReviewer"`
		} `json:"nodes"`
	} `json:"reviewRequests"`
	Reviews struct {
		Nodes []struct {
			State string `json:"state"`
		} `json:"nodes"`
	} `json:"reviews"`
	LatestOpinionatedReviews struct {
		Nodes []struct {
			State  string    `json:"state"`
			Author *gqlActor `json:"author"`
		} `json:"nodes"`
	} `json:"latestOpinionatedReviews"`
	ViewerLatestReview *struct {
		State string `json:"state"`
	} `json:"viewerLatestReview"`
	Commits struct {
		Nodes []struct {
			Commit struct {
				StatusCheckRollup *struct {
					State string `json:"state"`
				} `json:"statusCheckRollup"`
			} `json:"commit"`
		} `json:"nodes"`
	} `json:"commits"`
	TimelineItems gqlTimeline `json:"timelineItems"`
}

type gqlIssue struct {
	URL           string       `json:"url"`
	State         string       `json:"state"`
	Closed        bool         `json:"closed"`
	Author        *gqlActor    `json:"author"`
	Labels        gqlLabels    `json:"labels"`
	Assignees     gqlAssignees `json:"assignees"`
	TimelineItems gqlTimeline  `json:"timelineItems"`
}

const actorFields = `__typename login`

const pullRequestFields = `url state isDraft merged closed mergeable mergeStateStatus reviewDecision
author{` + actorFields + `}
labels(first:50){nodes{name}}
assignees(first:20){nodes{login}}
reviewRequests(first:30){nodes{requestedReviewer{__typename ... on User{login} ... on Bot{login} ... on Mannequin{login} ... on Team{name}}}}
reviews(first:50){nodes{state}}
latestOpinionatedReviews(first:50){nodes{state author{` + actorFields + `}}}
viewerLatestReview{state}
commits(last:1){nodes{commit{statusCheckRollup{state}}}}`

const issueFields = `url state closed
author{` + actorFields + `}
labels(first:50){nodes{name}}
assignees(first:20){nodes{login}}`

func timelineField(isPullRequest bool, since time.Time) string {
	itemTypes := "ISSUE_COMMENT"
	fragments := "... on IssueComment{author{" + actorFields + "} createdAt}"
	if isPullRequest {
		itemTypes += ",PULL_REQUEST_REVIEW"
		fragments += " ... on PullRequestReview{author{" + actorFields + "} createdAt}"
	}
	args := fmt.Sprintf("last:%d,itemTypes:[%s]", timelineItemsLimit, itemTypes)
	if !since.IsZero() {
		args += fmt.Sprintf(",since:%q", since.UTC().Format(time.RFC3339))
	}
	return "timelineItems(" + args + "){nodes{__typename " + fragments + "}}"
}

func buildBatchQuery(items []*item) (string, error) {
	var b strings.Builder
	b.WriteString("query{")
	for i, it := range items {
		owner, err := json.Marshal(it.owner)
		if err != nil {
			return "", err
		}
		repo, err := json.Marshal(it.repo)
		if err != nil {
			return "", err
		}
		since := it.n.GetLastReadAt().Time
		fmt.Fprintf(&b, "i%d:repository(owner:%s,name:%s){", i, owner, repo)
		if it.subjectType == "PullRequest" {
			fmt.Fprintf(&b, "pullRequest(number:%d){%s %s}", it.number, pullRequestFields, timelineField(true, since))
		} else {
			fmt.Fprintf(&b, "issue(number:%d){%s %s}", it.number, issueFields, timelineField(false, since))
		}
		b.WriteString("}")
	}
	b.WriteString("}")
	return b.String(), nil
}

type gqlResponse struct {
	Data   map[string]json.RawMessage `json:"data"`
	Errors []struct {
		Message string `json:"message"`
		Path    []any  `json:"path"`
	} `json:"errors"`
}

func (c *Client) graphQLURL() string {
	base := *c.client.BaseURL
	if strings.HasSuffix(base.Path, "/api/v3/") {
		base.Path = strings.TrimSuffix(base.Path, "v3/") + "graphql"
	} else {
		base.Path = strings.TrimSuffix(base.Path, "/") + "/graphql"
	}
	return base.String()
}

// graphQL posts a query, retrying once on a network error or a 5xx response.
func (c *Client) graphQL(ctx context.Context, query string) (*gqlResponse, error) {
	body, err := json.Marshal(map[string]string{"query": query})
	if err != nil {
		return nil, err
	}
	var lastErr error
	for range 2 {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.graphQLURL(), bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := c.client.Client().Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		b, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			lastErr = err
			continue
		}
		if resp.StatusCode >= 500 {
			lastErr = fmt.Errorf("graphql: %s", resp.Status)
			continue
		}
		if resp.StatusCode != http.StatusOK {
			return nil, &rejectedError{status: resp.Status, body: bytes.TrimSpace(b)}
		}
		var r gqlResponse
		if err := json.Unmarshal(b, &r); err != nil {
			lastErr = fmt.Errorf("graphql: failed to decode response (%s, %d bytes): %w", resp.Status, len(b), err)
			continue
		}
		return &r, nil
	}
	return nil, lastErr
}

func (c *Client) enrichBatch(ctx context.Context, items []*item, me string) error {
	query, err := buildBatchQuery(items)
	if err != nil {
		return err
	}
	r, err := c.graphQL(ctx, query)
	if err != nil {
		return err
	}
	if r.Data == nil && len(r.Errors) > 0 {
		return fmt.Errorf("graphql: %s", r.Errors[0].Message)
	}
	for i, it := range items {
		raw := r.Data[fmt.Sprintf("i%d", i)]
		var repo struct {
			PullRequest *gqlPullRequest `json:"pullRequest"`
			Issue       *gqlIssue       `json:"issue"`
		}
		if len(raw) > 0 && string(raw) != "null" {
			if err := json.Unmarshal(raw, &repo); err != nil {
				return fmt.Errorf("graphql: failed to decode %s/%s#%d: %w", it.owner, it.repo, it.number, err)
			}
		}
		switch {
		case it.subjectType == "PullRequest" && repo.PullRequest != nil:
			applyPullRequest(it, repo.PullRequest, me)
		case it.subjectType == "Issue" && repo.Issue != nil:
			applyIssue(it, repo.Issue, me)
		default:
			it.skip = true
			if c.verbose {
				slog.Warn("Pull request or issue not found, skipping", "owner", it.owner, "repo", it.repo, "number", it.number)
			}
		}
	}
	return nil
}

func applyCommon(it *item, htmlURL, state string, closed bool, author *gqlActor, labels gqlLabels, assignees gqlAssignees, timeline gqlTimeline, me string) {
	m := it.m
	it.htmlURL = htmlURL
	m["html_url"] = htmlURL
	m["state"] = state
	m["open"] = state == "open"
	m["closed"] = closed
	m["author"] = author.displayLogin()
	m["author_is_me"] = author != nil && author.Login == me
	m["labels"] = lo.Map(labels.Nodes, func(l gqlName, _ int) string { return l.Name })
	m["assignees"] = lo.Map(assignees.Nodes, func(a gqlLogin, _ int) string { return a.Login })
	newByOthers, commenters := newComments(timeline, it.n.GetLastReadAt().Time, me)
	m["new_comments_by_others"] = newByOthers
	m["new_commenters"] = commenters
}

// newComments reports whether a human other than me commented or reviewed after
// lastReadAt, and lists everyone except me who did. Bots are listed but do not
// count as new comments.
func newComments(timeline gqlTimeline, lastReadAt time.Time, me string) (bool, []string) {
	found := false
	commenters := []string{}
	for _, n := range timeline.Nodes {
		if n.Author == nil || n.Author.Login == me {
			continue
		}
		if !lastReadAt.IsZero() && !n.CreatedAt.After(lastReadAt) {
			continue
		}
		if n.Author.Typename != "Bot" {
			found = true
		}
		if login := n.Author.displayLogin(); !slices.Contains(commenters, login) {
			commenters = append(commenters, login)
		}
	}
	return found, commenters
}

func applyIssue(it *item, is *gqlIssue, me string) {
	applyCommon(it, is.URL, strings.ToLower(is.State), is.Closed, is.Author, is.Labels, is.Assignees, is.TimelineItems, me)
}

func applyPullRequest(it *item, pr *gqlPullRequest, me string) {
	m := it.m
	state := "open"
	if pr.State != "OPEN" {
		state = "closed"
	}
	applyCommon(it, pr.URL, state, pr.Closed, pr.Author, pr.Labels, pr.Assignees, pr.TimelineItems, me)
	it.isMerged = pr.Merged
	m["draft"] = pr.IsDraft
	m["merged"] = pr.Merged
	m["mergeable"] = pr.Mergeable == "MERGEABLE"
	m["mergeable_state"] = strings.ToLower(pr.MergeStateStatus)
	if pr.ReviewDecision != nil {
		m["review_decision"] = *pr.ReviewDecision
	}

	reviewers, teams := []string{}, []string{}
	for _, n := range pr.ReviewRequests.Nodes {
		r := n.RequestedReviewer
		switch {
		case r == nil:
		case r.Typename == "Team":
			teams = append(teams, r.Name)
		default:
			reviewers = append(reviewers, r.Login)
		}
	}
	m["reviewers"] = reviewers
	m["review_teams"] = teams

	states := []string{}
	for _, r := range pr.Reviews.Nodes {
		states = append(states, r.State)
		if r.State == "APPROVED" {
			m["approved"] = true
		}
	}
	m["review_states"] = states
	m["my_review"] = myReview(pr, me)

	rollup := ""
	if len(pr.Commits.Nodes) > 0 && pr.Commits.Nodes[0].Commit.StatusCheckRollup != nil {
		rollup = pr.Commits.Nodes[0].Commit.StatusCheckRollup.State
	}
	applyChecks(m, rollup)
}

// myReview returns my latest approving or blocking review state, so that a
// comment posted after an approval does not hide the approval. Without one, it
// falls back to my latest review of any kind.
func myReview(pr *gqlPullRequest, me string) string {
	for _, r := range pr.LatestOpinionatedReviews.Nodes {
		if r.Author != nil && r.Author.Login == me {
			return r.State
		}
	}
	if pr.ViewerLatestReview != nil && pr.ViewerLatestReview.State != "PENDING" {
		return pr.ViewerLatestReview.State
	}
	return ""
}

// applyChecks maps the combined state of commit statuses and check runs. A
// commit without any status or check counts as passed.
func applyChecks(m map[string]any, rollup string) {
	passed := rollup == "" || rollup == "SUCCESS"
	failed := rollup == "FAILURE" || rollup == "ERROR"
	m["status_passed"] = passed
	m["checks_passed"] = passed
	m["passed"] = passed
	m["failed"] = failed
	m["in_progress"] = !passed && !failed
}

type decision struct {
	it                      *item
	open, done, unsub, read bool
}

// act decides every action in notification order before calling the API, so
// that the max limits pick the same notifications on every run.
func (c *Client) act(ctx context.Context, items []*item) error {
	cfg := c.config
	doneLeft, unsubLeft, readLeft, openLeft, listLeft := cfg.Done.Max, cfg.Unsubscribe.Max, cfg.Read.Max, cfg.Open.Max, cfg.List.Max
	var decisions []decision
	for _, it := range items {
		if it.skip {
			continue
		}
		d := decision{it: it}
		m := it.m
		if openLeft > 0 && evalCond(cfg.Open.Conditions, m) {
			d.open = true
			d.done = cfg.Open.ThenDone
			openLeft--
			m["unread"] = false
		}
		if !d.open {
			switch {
			case doneLeft > 0 && evalCond(cfg.Done.Conditions, m):
				d.done = true
				doneLeft--
				m["unread"] = false
			case unsubLeft > 0 && evalCond(cfg.Unsubscribe.Conditions, m):
				d.unsub = true
				unsubLeft--
				m["unread"] = false
			case readLeft > 0 && evalCond(cfg.Read.Conditions, m):
				d.read = true
				readLeft--
				m["unread"] = false
			}
		}
		if listLeft > 0 && evalCond(cfg.List.Conditions, m) {
			listLeft--
			if err := c.printItem(it); err != nil {
				return err
			}
		}
		decisions = append(decisions, d)
	}

	var errs []error
	for i := range decisions {
		d := &decisions[i]
		if !d.open {
			continue
		}
		if err := c.openURL(d.it.htmlURL); err != nil {
			errs = append(errs, fmt.Errorf("failed to open %s: %w", d.it.htmlURL, err))
			d.done = false
		}
	}

	var emu sync.Mutex
	eg, ctx := errgroup.WithContext(ctx)
	eg.SetLimit(apiConcurrency)
	for _, d := range decisions {
		if !d.done && !d.unsub && !d.read {
			continue
		}
		eg.Go(func() error {
			if err := c.apply(ctx, d); err != nil {
				slog.Warn("Failed to update notification", "owner", d.it.owner, "repo", d.it.repo, "number", d.it.number, "error", err)
				emu.Lock()
				errs = append(errs, err)
				emu.Unlock()
			}
			return nil
		})
	}
	_ = eg.Wait()
	if len(errs) > 0 {
		return fmt.Errorf("%d notification(s) failed: %w", len(errs), errors.Join(errs...))
	}
	return nil
}

func (c *Client) apply(ctx context.Context, d decision) error {
	id := d.it.n.GetID()
	switch {
	case d.done:
		n, err := strconv.ParseInt(id, 10, 64)
		if err != nil {
			return fmt.Errorf("failed to parse notification ID: %w", err)
		}
		if _, err := c.client.Activity.MarkThreadDone(ctx, n); err != nil {
			return fmt.Errorf("failed to mark notification as done: %w", err)
		}
	case d.unsub:
		if _, err := c.client.Activity.DeleteThreadSubscription(ctx, id); err != nil {
			return fmt.Errorf("failed to unsubscribe from notification: %w", err)
		}
	case d.read:
		if _, err := c.client.Activity.MarkThreadRead(ctx, id); err != nil {
			return fmt.Errorf("failed to mark notification as read: %w", err)
		}
	}
	return nil
}

func (c *Client) printItem(it *item) error {
	m := it.m
	mark := "▬"
	switch {
	case m["state"] == "open":
		if m["draft"] == true {
			mark = draftC.Sprint(mark)
		} else {
			mark = openC.Sprint(mark)
		}
	case it.isMerged:
		mark = mergedC.Sprint(mark)
	case m["state"] == "closed":
		mark = closedC.Sprint(mark)
	}
	statusMark := "●"
	switch {
	case m["passed"] == true:
		statusMark = passedC.Sprint(statusMark)
	case m["in_progress"] == true:
		statusMark = inProgressC.Sprint(statusMark)
	case m["failed"] == true:
		statusMark = failedC.Sprint(statusMark)
	default:
		statusMark = ""
	}
	ref := fmt.Sprintf(" %s/%s", it.owner, it.repo)
	if n, ok := m["number"].(int); ok && n >= 0 {
		ref += fmt.Sprintf(" #%d", n)
	}
	if _, err := fmt.Fprintf(c.w, "%s\n", mark+numberC.Sprint(ref)+" "+statusMark); err != nil {
		return err
	}
	if termlink.SupportsHyperlinks() {
		_, err := fmt.Fprintf(c.w, "  %s\n", termlink.Link(titleC.Sprint(it.title), it.htmlURL))
		return err
	}
	_, err := fmt.Fprintf(c.w, "  %s ( %s )\n", titleC.Sprint(it.title), it.htmlURL)
	return err
}

func evalCond(cond []string, m map[string]any) bool {
	if len(cond) == 0 {
		return false
	}
	joined := "(" + strings.Join(lo.Map(cond, func(cond string, _ int) string {
		if cond == "*" {
			return "true"
		}
		return cond
	}), ") || (") + ")"
	v, err := expr.Eval(joined, m)
	if err != nil {
		slog.Error("Failed to evaluate condition", "cond", joined, "error", err)
		return false
	}
	switch tf := v.(type) {
	case bool:
		return tf
	default:
		slog.Error("Condition did not evaluate to boolean", "cond", joined, "value", tf, "type", fmt.Sprintf("%T", tf))
		return false
	}
}

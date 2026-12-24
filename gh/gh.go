package gh

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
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
	"golang.org/x/sync/errgroup"
)

const (
	notificationsPerPage = 50 // GET /notifications accepts at most 50 per page
	graphQLBatchSize     = 25
	timelineItemsLimit   = 10
	apiConcurrency       = 8
	listConcurrency      = 5
)

type Client struct {
	config     *profile.Profile
	client     *github.Client
	graphQLURL string
	w          io.Writer
	verbose    bool
	openURL    func(string) error
	me         string
	fields     fieldSet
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

type item struct {
	n           *github.Notification
	m           map[string]any
	subjectType string
	title       string
	owner       string
	repo        string
	number      int
	skip        bool
}

func (it *item) htmlURL() string {
	s, _ := it.m["html_url"].(string)
	return s
}

func New(cfg *profile.Profile, w io.Writer, verbose bool) (*Client, error) {
	client, err := factory.NewGithubClient()
	if err != nil {
		return nil, err
	}
	_, _, _, v4ep := factory.GetTokenAndEndpoints()
	return newClient(cfg, client, v4ep, w, verbose), nil
}

func newClient(cfg *profile.Profile, client *github.Client, graphQLURL string, w io.Writer, verbose bool) *Client {
	return &Client{
		config:     cfg,
		client:     client,
		graphQLURL: graphQLURL,
		w:          w,
		verbose:    verbose,
		openURL:    browser.OpenURL,
		fields:     usedFields(cfg),
	}
}

func (c *Client) Triage(ctx context.Context) error {
	r := c.newRun()
	if !r.active() {
		return nil
	}
	items, err := c.items(ctx)
	if err != nil {
		return err
	}
	stopped := false
	for window := range windows(items) {
		if !r.active() {
			if c.verbose {
				slog.Info("All actions reached max or have no conditions; skipping the remaining notifications")
			}
			break
		}
		if err := c.enrich(ctx, window, !stopped); err != nil {
			slog.Warn("Stopped fetching pull requests, issues and discussions; the remaining ones are skipped", "error", err)
			stopped = true
		}
		for _, it := range window {
			if err := r.decide(ctx, it); err != nil {
				_ = r.wait()
				return err
			}
		}
	}
	return r.wait()
}

// items lists every notification page before anything is changed on GitHub,
// so that marking threads as done or read does not shift the pages being read.
func (c *Client) items(ctx context.Context) ([]*item, error) {
	var notifications []*github.Notification
	eg, egCtx := errgroup.WithContext(ctx)
	if c.me == "" {
		eg.Go(func() error {
			u, _, err := c.client.Users.Get(egCtx, "")
			if err != nil {
				return fmt.Errorf("failed to get authenticated user: %w", err)
			}
			c.me = u.GetLogin()
			return nil
		})
	}
	eg.Go(func() error {
		var err error
		notifications, err = c.listNotifications(egCtx)
		return err
	})
	if err := eg.Wait(); err != nil {
		return nil, err
	}
	items := make([]*item, 0, len(notifications))
	for _, n := range notifications {
		if it := newItem(n, c.me); it != nil {
			items = append(items, it)
		}
	}
	return items, nil
}

// listNotifications fetches the first page, then the pages up to the last one
// it tells about at the same time, and so on while GitHub reports more pages.
func (c *Client) listNotifications(ctx context.Context) ([]*github.Notification, error) {
	var all []*github.Notification
	for from, to := 1, 1; from != 0; {
		pages := make([][]*github.Notification, to-from+1)
		resps := make([]*github.Response, len(pages))
		eg, egCtx := errgroup.WithContext(ctx)
		eg.SetLimit(listConcurrency)
		for i := range pages {
			eg.Go(func() error {
				var err error
				pages[i], resps[i], err = c.listPage(egCtx, from+i)
				return err
			})
		}
		if err := eg.Wait(); err != nil {
			return nil, err
		}
		all = slices.Concat(all, slices.Concat(pages...))
		if len(pages[len(pages)-1]) == 0 {
			break
		}
		tail := resps[len(resps)-1]
		from, to = tail.NextPage, max(tail.NextPage, tail.LastPage)
	}
	// A notification that arrives while listing can shift one onto the next page.
	return lo.UniqBy(all, func(n *github.Notification) string { return n.GetID() }), nil
}

func (c *Client) listPage(ctx context.Context, page int) ([]*github.Notification, *github.Response, error) {
	q := url.Values{}
	q.Set("per_page", strconv.Itoa(notificationsPerPage))
	q.Set("page", strconv.Itoa(page))
	if c.config.IncludeRead {
		q.Set("all", "true")
		q.Set("is_done", "false")
	}
	req, err := c.client.NewRequest(http.MethodGet, "notifications?"+q.Encode(), nil)
	if err != nil {
		return nil, nil, err
	}
	var ns []*github.Notification
	resp, err := c.client.Do(ctx, req, &ns)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to list notifications: %w", err)
	}
	return ns, resp, nil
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
		actionsURL := n.GetRepository().GetHTMLURL() + "/actions"
		if sm := checkSuiteTitleRe.FindStringSubmatch(it.title); sm != nil {
			m["workflow"] = sm[1]
			m["conclusion"] = sm[2]
			m["branch"] = sm[3]
			actionsURL += "?query=" + url.QueryEscape("branch:"+sm[3])
		}
		m["html_url"] = actionsURL
	default:
		slog.Warn("Unknown subject type", "type", it.subjectType, "url", n.GetSubject().GetURL())
		return nil
	}
	return it
}

// fetchedByGraphQL reports whether an item is filled in by a batched query.
func fetchedByGraphQL(it *item) bool {
	switch it.subjectType {
	case "PullRequest", "Issue", "Discussion":
		return true
	}
	return false
}

// windows splits items in order so that each window holds graphQLBatchSize
// items for one query, plus the notifications in between that need no query.
func windows(items []*item) iter.Seq[[]*item] {
	return func(yield func([]*item) bool) {
		start, n := 0, 0
		for i, it := range items {
			if !fetchedByGraphQL(it) {
				continue
			}
			if n == graphQLBatchSize {
				if !yield(items[start:i]) {
					return
				}
				start, n = i, 0
			}
			n++
		}
		if start < len(items) {
			yield(items[start:])
		}
	}
}

// enrich fetches what the items point to. Queries run one at a time: GitHub's
// secondary rate limits count concurrent requests and the server time each
// query takes. When GitHub rejects a query, the items it could not fetch are
// skipped and the error is returned so that the caller stops querying; with
// query false, they are skipped without a query.
func (c *Client) enrich(ctx context.Context, items []*item, query bool) error {
	var batch []*item
	for _, it := range items {
		switch {
		case fetchedByGraphQL(it):
			batch = append(batch, it)
		case it.subjectType == "Release":
			c.enrichRelease(ctx, it)
		}
	}
	if len(batch) == 0 {
		return nil
	}
	if !query {
		skipAll(batch)
		return nil
	}
	if err := c.enrichBatchOrSplit(ctx, batch); err != nil {
		skipAll(batch)
		return err
	}
	return nil
}

func skipAll(items []*item) {
	for _, it := range items {
		it.skip = true
	}
}

// enrichBatchOrSplit halves a batch that times out or fails on the server,
// since GitHub may give up on a heavy query, until a single item fails on its
// own and is skipped. It returns the error when splitting cannot help, such as
// a rate limit or an invalid query.
func (c *Client) enrichBatchOrSplit(ctx context.Context, items []*item) error {
	start := time.Now()
	err := c.enrichBatch(ctx, items)
	if c.verbose {
		slog.Info("Fetched pull requests, issues and discussions", "count", len(items), "duration", time.Since(start), "error", err)
	}
	switch {
	case err == nil:
		return nil
	case !splittable(err) || ctx.Err() != nil:
		return err
	case len(items) > 1:
		half := len(items) / 2
		if err := c.enrichBatchOrSplit(ctx, items[:half]); err != nil {
			skipAll(items[half:])
			return err
		}
		return c.enrichBatchOrSplit(ctx, items[half:])
	}
	slog.Warn("Failed to fetch notification subject, skipping", "owner", items[0].owner, "repo", items[0].repo, "number", items[0].number, "error", err)
	items[0].skip = true
	return nil
}

// queryError is a GraphQL response with errors and no data.
type queryError struct {
	message string
	errType string
}

func (e *queryError) Error() string {
	return "graphql: " + e.message
}

// serverSide reports whether the server gave up on the query, which GitHub
// reports with HTTP 200, rather than rejecting it (rate limit, invalid query).
func (e *queryError) serverSide() bool {
	if e.errType == "RATE_LIMITED" {
		return false
	}
	msg := strings.ToLower(e.message)
	return strings.Contains(msg, "timeout") || strings.Contains(msg, "something went wrong")
}

// splittable reports whether a smaller query may succeed: the server failed
// or gave up (5xx, timeout, broken body), as opposed to rejecting the request.
func splittable(err error) bool {
	var errResp *github.ErrorResponse
	if errors.As(err, &errResp) {
		return errResp.Response != nil && errResp.Response.StatusCode >= http.StatusInternalServerError
	}
	var qErr *queryError
	if errors.As(err, &qErr) {
		return qErr.serverSide()
	}
	var rateErr *github.RateLimitError
	var abuseErr *github.AbuseRateLimitError
	return !errors.As(err, &rateErr) && !errors.As(err, &abuseErr)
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
	it.m["html_url"] = r.GetHTMLURL()
}

// gqlActor is the author of a comment or review, or a requested reviewer.
// Bot logins get the "[bot]" suffix that the REST API uses.
type gqlActor struct {
	Typename string `json:"__typename"`
	Login    string `json:"login"`
}

func (a *gqlActor) UnmarshalJSON(b []byte) error {
	type raw gqlActor
	if err := json.Unmarshal(b, (*raw)(a)); err != nil {
		return err
	}
	if a.Typename == "Bot" && !strings.HasSuffix(a.Login, "[bot]") {
		a.Login += "[bot]"
	}
	return nil
}

func (a *gqlActor) login() string {
	if a == nil {
		return ""
	}
	return a.Login
}

type gqlName struct {
	Name string `json:"name"`
}

type gqlLogin struct {
	Login string `json:"login"`
}

type gqlTimelineItem struct {
	Author      *gqlActor  `json:"author"`
	CreatedAt   time.Time  `json:"createdAt"`
	SubmittedAt *time.Time `json:"submittedAt"`
	State       string     `json:"state"`
	Body        string     `json:"body"`
	Comments    struct {
		TotalCount int `json:"totalCount"`
	} `json:"comments"`
}

// bareApproval reports whether a review only approves, with no text and no
// inline comments, so that another reviewer's approval is not taken for a
// reply.
func (t gqlTimelineItem) bareApproval() bool {
	return t.State == "APPROVED" && strings.TrimSpace(t.Body) == "" && t.Comments.TotalCount == 0
}

// postedAt is when others could see the item: a review is posted when it is
// submitted, which can be long after it was started.
func (t gqlTimelineItem) postedAt() time.Time {
	if t.SubmittedAt != nil {
		return *t.SubmittedAt
	}
	return t.CreatedAt
}

// gqlCommon holds the fields of pull requests, issues and discussions.
type gqlCommon struct {
	URL    string    `json:"url"`
	Closed bool      `json:"closed"`
	Author *gqlActor `json:"author"`
	Labels struct {
		Nodes []gqlName `json:"nodes"`
	} `json:"labels"`
}

// gqlThread holds the fields of pull requests and issues.
type gqlThread struct {
	gqlCommon
	Assignees struct {
		Nodes []gqlLogin `json:"nodes"`
	} `json:"assignees"`
	TimelineItems struct {
		Nodes []gqlTimelineItem `json:"nodes"`
	} `json:"timelineItems"`
}

type gqlDiscussion struct {
	gqlCommon
	IsAnswered bool `json:"isAnswered"`
}

type gqlPullRequest struct {
	gqlThread
	IsDraft          bool    `json:"isDraft"`
	Merged           bool    `json:"merged"`
	Mergeable        string  `json:"mergeable"`
	MergeStateStatus string  `json:"mergeStateStatus"`
	ReviewDecision   *string `json:"reviewDecision"`
	ReviewRequests   struct {
		Nodes []struct {
			RequestedReviewer *gqlActor `json:"requestedReviewer"`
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
}

// timelineSelection fetches the latest comments and reviews. They are compared with
// last_read_at locally rather than with the since argument, so that a review
// started before last_read_at and submitted after it is not dropped.
func timelineSelection(isPullRequest bool) selection {
	itemTypes := "ISSUE_COMMENT"
	fragments := "... on IssueComment{author{" + actorFields + "} createdAt}"
	if isPullRequest {
		itemTypes += ",PULL_REQUEST_REVIEW"
		fragments += " ... on PullRequestReview{author{" + actorFields + "} createdAt submittedAt state body comments{totalCount}}"
	}
	return selection{
		query:  fmt.Sprintf("timelineItems(last:%d,itemTypes:[%s]){nodes{%s}}", timelineItemsLimit, itemTypes, fragments),
		fields: []string{"new_comments_by_others", "new_commenters"},
	}
}

func buildBatchQuery(items []*item, fields fieldSet) (string, error) {
	pullRequestFields := fields.selectFields(pullRequestSelections)
	issueFields := fields.selectFields(issueSelections)
	discussionFields := fields.selectFields(discussionSelections)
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
		fmt.Fprintf(&b, "i%d:repository(owner:%s,name:%s){", i, owner, repo)
		switch it.subjectType {
		case "PullRequest":
			fmt.Fprintf(&b, "pullRequest(number:%d){%s}", it.number, pullRequestFields)
		case "Issue":
			fmt.Fprintf(&b, "issue(number:%d){%s}", it.number, issueFields)
		case "Discussion":
			fmt.Fprintf(&b, "discussion(number:%d){%s}", it.number, discussionFields)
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
		Type    string `json:"type"`
	} `json:"errors"`
}

func (c *Client) graphQL(ctx context.Context, query string) (*gqlResponse, error) {
	req, err := c.client.NewRequest(http.MethodPost, c.graphQLURL, map[string]string{"query": query})
	if err != nil {
		return nil, err
	}
	var r gqlResponse
	if _, err := c.client.Do(ctx, req, &r); err != nil {
		return nil, err
	}
	if r.Data == nil && len(r.Errors) > 0 {
		return nil, &queryError{message: r.Errors[0].Message, errType: r.Errors[0].Type}
	}
	return &r, nil
}

func (c *Client) enrichBatch(ctx context.Context, items []*item) error {
	query, err := buildBatchQuery(items, c.fields)
	if err != nil {
		return err
	}
	r, err := c.graphQL(ctx, query)
	if err != nil {
		return err
	}
	for i, it := range items {
		raw := r.Data[fmt.Sprintf("i%d", i)]
		var repo struct {
			PullRequest *gqlPullRequest `json:"pullRequest"`
			Issue       *gqlThread      `json:"issue"`
			Discussion  *gqlDiscussion  `json:"discussion"`
		}
		if len(raw) > 0 && string(raw) != "null" {
			if err := json.Unmarshal(raw, &repo); err != nil {
				return fmt.Errorf("graphql: failed to decode %s/%s#%d: %w", it.owner, it.repo, it.number, err)
			}
		}
		switch {
		case it.subjectType == "PullRequest" && repo.PullRequest != nil:
			applyPullRequest(it, repo.PullRequest, c.me)
		case it.subjectType == "Issue" && repo.Issue != nil:
			applyThread(it, repo.Issue, c.me)
		case it.subjectType == "Discussion" && repo.Discussion != nil:
			applyCommon(it, &repo.Discussion.gqlCommon, c.me)
			it.m["answered"] = repo.Discussion.IsAnswered
		default:
			it.skip = true
			if c.verbose {
				slog.Warn("Notification subject not found, skipping", "type", it.subjectType, "owner", it.owner, "repo", it.repo, "number", it.number)
			}
		}
	}
	return nil
}

func applyCommon(it *item, x *gqlCommon, me string) {
	m := it.m
	m["html_url"] = x.URL
	m["state"] = lo.Ternary(x.Closed, "closed", "open")
	m["open"] = !x.Closed
	m["closed"] = x.Closed
	m["author"] = x.Author.login()
	m["author_is_me"] = x.Author.login() == me
	m["labels"] = lo.Map(x.Labels.Nodes, func(l gqlName, _ int) string { return l.Name })
}

func applyThread(it *item, t *gqlThread, me string) {
	applyCommon(it, &t.gqlCommon, me)
	it.m["assignees"] = lo.Map(t.Assignees.Nodes, func(a gqlLogin, _ int) string { return a.Login })
	newByOthers, commenters := newComments(t.TimelineItems.Nodes, it.n.GetLastReadAt().Time, me)
	it.m["new_comments_by_others"] = newByOthers
	it.m["new_commenters"] = commenters
}

// newComments reports whether a human other than me commented or reviewed after
// lastReadAt, and lists everyone except me who did. Bots and approvals with no
// text and no inline comments are listed but do not count as new comments.
func newComments(timeline []gqlTimelineItem, lastReadAt time.Time, me string) (bool, []string) {
	found := false
	commenters := []string{}
	for _, n := range timeline {
		if n.Author == nil || n.Author.Login == me {
			continue
		}
		if !lastReadAt.IsZero() && !n.postedAt().After(lastReadAt) {
			continue
		}
		if n.Author.Typename != "Bot" && !n.bareApproval() {
			found = true
		}
		if !slices.Contains(commenters, n.Author.Login) {
			commenters = append(commenters, n.Author.Login)
		}
	}
	return found, commenters
}

func applyPullRequest(it *item, pr *gqlPullRequest, me string) {
	applyThread(it, &pr.gqlThread, me)
	m := it.m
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
			teams = append(teams, r.Login)
		default:
			reviewers = append(reviewers, r.Login)
		}
	}
	m["reviewers"] = reviewers
	m["review_teams"] = teams

	states := []string{}
	for _, r := range pr.Reviews.Nodes {
		states = append(states, r.State)
	}
	m["review_states"] = states
	m["approved"] = slices.Contains(states, "APPROVED")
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
		if r.Author.login() == me {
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

type operation int

const (
	opNone operation = iota
	opDone
	opUnsubscribe
	opRead
)

// run holds the state of one Triage: the remaining max of each action and
// the API calls that mark notifications.
type run struct {
	c                                                 *Client
	doneLeft, unsubLeft, readLeft, openLeft, listLeft int
	eg                                                errgroup.Group
	mu                                                sync.Mutex
	errs                                              []error
}

func (c *Client) newRun() *run {
	cfg := c.config
	r := &run{
		c:         c,
		doneLeft:  cfg.Done.Max,
		unsubLeft: cfg.Unsubscribe.Max,
		readLeft:  cfg.Read.Max,
		openLeft:  cfg.Open.Max,
		listLeft:  cfg.List.Max,
	}
	r.eg.SetLimit(apiConcurrency)
	return r
}

// active reports whether any action can still match, so that the remaining
// notifications are not fetched for nothing.
func (r *run) active() bool {
	cfg := r.c.config
	return (r.openLeft > 0 && len(cfg.Open.Conditions) > 0) ||
		(r.doneLeft > 0 && len(cfg.Done.Conditions) > 0) ||
		(r.unsubLeft > 0 && len(cfg.Unsubscribe.Conditions) > 0) ||
		(r.readLeft > 0 && len(cfg.Read.Conditions) > 0) ||
		(r.listLeft > 0 && len(cfg.List.Conditions) > 0)
}

// decide picks the action for an item in notification order, so that the max
// limits pick the same notifications on every run. It opens the browser at
// once and leaves marking the notification to background API calls.
func (r *run) decide(ctx context.Context, it *item) error {
	if it.skip {
		return nil
	}
	cfg := r.c.config
	open, op := false, opNone
	m := it.m
	switch {
	case r.openLeft > 0 && evalCond(cfg.Open.Conditions, m):
		open = true
		r.openLeft--
		if cfg.Open.ThenDone {
			op = opDone
		}
	case r.doneLeft > 0 && evalCond(cfg.Done.Conditions, m):
		op = opDone
		r.doneLeft--
	case r.unsubLeft > 0 && evalCond(cfg.Unsubscribe.Conditions, m):
		op = opUnsubscribe
		r.unsubLeft--
	case r.readLeft > 0 && m["unread"] == true && evalCond(cfg.Read.Conditions, m):
		op = opRead
		r.readLeft--
	}
	if open || op != opNone {
		m["unread"] = false
	}
	if r.listLeft > 0 && evalCond(cfg.List.Conditions, m) {
		r.listLeft--
		if err := r.c.printItem(it); err != nil {
			return err
		}
	}
	if open {
		if err := r.c.openURL(it.htmlURL()); err != nil {
			r.addErr(fmt.Errorf("failed to open %s: %w", it.htmlURL(), err))
			op = opNone
		}
	}
	if op != opNone {
		r.eg.Go(func() error {
			if err := r.c.apply(ctx, it, op); err != nil {
				slog.Warn("Failed to update notification", "owner", it.owner, "repo", it.repo, "number", it.number, "error", err)
				r.addErr(err)
			}
			return nil
		})
	}
	return nil
}

func (r *run) addErr(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.errs = append(r.errs, err)
}

// wait waits for the API calls and reports every failure.
func (r *run) wait() error {
	_ = r.eg.Wait()
	if len(r.errs) > 0 {
		return fmt.Errorf("%d notification(s) failed: %w", len(r.errs), errors.Join(r.errs...))
	}
	return nil
}

func (c *Client) apply(ctx context.Context, it *item, op operation) error {
	id := it.n.GetID()
	switch op {
	case opDone:
		n, err := strconv.ParseInt(id, 10, 64)
		if err != nil {
			return fmt.Errorf("failed to parse notification ID: %w", err)
		}
		if _, err := c.client.Activity.MarkThreadDone(ctx, n); err != nil {
			return fmt.Errorf("failed to mark notification as done: %w", err)
		}
	case opUnsubscribe:
		if _, err := c.client.Activity.DeleteThreadSubscription(ctx, id); err != nil {
			return fmt.Errorf("failed to unsubscribe from notification: %w", err)
		}
	case opRead:
		if _, err := c.client.Activity.MarkThreadRead(ctx, id); err != nil {
			return fmt.Errorf("failed to mark notification as read: %w", err)
		}
	}
	return nil
}

// printedFields are the condition fields printItem reads.
var printedFields = []string{"html_url", "number", "state", "draft", "merged", "passed", "in_progress", "failed"}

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
	case m["merged"] == true:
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
		_, err := fmt.Fprintf(c.w, "  %s\n", termlink.Link(titleC.Sprint(it.title), it.htmlURL()))
		return err
	}
	_, err := fmt.Fprintf(c.w, "  %s ( %s )\n", titleC.Sprint(it.title), it.htmlURL())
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

package gh

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-github/v71/github"
	"github.com/k1LoW/gh-triage/profile"
)

const lastRead = "2026-12-01T00:00:00Z"

type fakeGitHub struct {
	mu            sync.Mutex
	notifications []map[string]any
	pulls         map[string]any // alias payload by "owner/repo#number"
	listQueries   []url.Values
	userCalls     int
	graphqlCalls  int
	graphqlStatus int
	graphqlQuery  string // the last query
	noLastPage    bool   // leave rel="last" out of the Link header
	done          []string
	read          []string
}

func (f *fakeGitHub) handler(t *testing.T) http.Handler {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /user", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.userCalls++
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"login": "me"})
	})
	mux.HandleFunc("GET /notifications", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.listQueries = append(f.listQueries, r.URL.Query())
		f.mu.Unlock()
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		perPage, _ := strconv.Atoi(r.URL.Query().Get("per_page"))
		last := max(1, (len(f.notifications)+perPage-1)/perPage)
		if page < last {
			link := fmt.Sprintf(`<http://%s/notifications?page=%d>; rel="next"`, r.Host, page+1)
			if !f.noLastPage {
				link += fmt.Sprintf(`, <http://%s/notifications?page=%d>; rel="last"`, r.Host, last)
			}
			w.Header().Set("Link", link)
		}
		start := min((page-1)*perPage, len(f.notifications))
		_ = json.NewEncoder(w).Encode(f.notifications[start:min(start+perPage, len(f.notifications))])
	})
	mux.HandleFunc("DELETE /notifications/threads/{id}", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.done = append(f.done, r.PathValue("id"))
		f.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("PATCH /notifications/threads/{id}", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.read = append(f.read, r.PathValue("id"))
		f.mu.Unlock()
		w.WriteHeader(http.StatusResetContent)
	})
	mux.HandleFunc("POST /graphql", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.graphqlCalls++
		f.mu.Unlock()
		if f.graphqlStatus != 0 {
			w.WriteHeader(f.graphqlStatus)
			_, _ = w.Write([]byte(`{"message":"You have exceeded a secondary rate limit."}`))
			return
		}
		var body struct{ Query string }
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode graphql body: %v", err)
		}
		f.mu.Lock()
		f.graphqlQuery = body.Query
		f.mu.Unlock()
		data := map[string]any{}
		for i := 0; ; i++ {
			alias := fmt.Sprintf("i%d:repository(owner:", i)
			idx := strings.Index(body.Query, alias)
			if idx < 0 {
				break
			}
			var owner, repo, kind string
			var number int
			rest := body.Query[idx+len(alias):]
			if _, err := fmt.Sscanf(strings.NewReplacer(`"`, " ", ",name:", " ", "){", " ", "(number:", " ").Replace(rest), "%s %s %s %d", &owner, &repo, &kind, &number); err != nil {
				t.Errorf("parse alias %d: %v", i, err)
			}
			data[fmt.Sprintf("i%d", i)] = map[string]any{kind: f.pulls[fmt.Sprintf("%s/%s#%d", owner, repo, number)]}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	})
	return mux
}

func notification(id, typ, reason string, unread bool, number int, title string) map[string]any {
	subjectURL := ""
	switch typ {
	case "PullRequest":
		subjectURL = fmt.Sprintf("https://api.github.com/repos/org/repo/pulls/%d", number)
	case "Issue":
		subjectURL = fmt.Sprintf("https://api.github.com/repos/org/repo/issues/%d", number)
	case "Discussion":
		subjectURL = fmt.Sprintf("https://api.github.com/repos/org/repo/discussions/%d", number)
	}
	n := map[string]any{
		"id":           id,
		"reason":       reason,
		"unread":       unread,
		"updated_at":   "2026-12-10T00:00:00Z",
		"last_read_at": lastRead,
		"repository":   map[string]any{"name": "repo", "owner": map[string]any{"login": "org"}, "html_url": "https://github.com/org/repo"},
		"subject":      map[string]any{"type": typ, "title": title, "url": subjectURL},
	}
	return n
}

func actor(login string) map[string]any {
	return map[string]any{"__typename": "User", "login": login}
}

func comment(typ string, a map[string]any, at string) map[string]any {
	return map[string]any{"__typename": typ, "author": a, "createdAt": at}
}

func pull(author string, opinionated []map[string]any, timeline []map[string]any) map[string]any {
	return map[string]any{
		"url": "https://github.com/org/repo/pull/x", "isDraft": false, "merged": false, "closed": false,
		"mergeable": "MERGEABLE", "mergeStateStatus": "CLEAN", "reviewDecision": "APPROVED",
		"author":                   actor(author),
		"labels":                   map[string]any{"nodes": []any{}},
		"assignees":                map[string]any{"nodes": []any{}},
		"reviewRequests":           map[string]any{"nodes": []any{}},
		"reviews":                  map[string]any{"nodes": []any{map[string]any{"state": "APPROVED"}}},
		"latestOpinionatedReviews": map[string]any{"nodes": opinionated},
		"viewerLatestReview":       map[string]any{"state": "COMMENTED"},
		"commits":                  map[string]any{"nodes": []any{map[string]any{"commit": map[string]any{"statusCheckRollup": map[string]any{"state": "SUCCESS"}}}}},
		"timelineItems":            map[string]any{"nodes": timeline},
	}
}

func newTestClient(t *testing.T, cfg *profile.Profile, f *fakeGitHub) (*Client, *bytes.Buffer, *[]string) {
	t.Helper()
	srv := httptest.NewServer(f.handler(t))
	t.Cleanup(srv.Close)
	gc := github.NewClient(nil)
	u, _ := url.Parse(srv.URL + "/")
	gc.BaseURL = u
	out := &bytes.Buffer{}
	c := newClient(cfg, gc, srv.URL+"/graphql", out, false)
	opened := &[]string{}
	c.openURL = func(u string) error {
		*opened = append(*opened, u)
		return nil
	}
	return c, out, opened
}

func collectFields(t *testing.T, c *Client) map[string]map[string]any {
	t.Helper()
	items, err := c.items(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err := c.enrich(context.Background(), items, true); err != nil {
		t.Fatal(err)
	}
	got := map[string]map[string]any{}
	for _, it := range items {
		if !it.skip {
			got[it.n.GetID()] = it.m
		}
	}
	return got
}

func TestFields(t *testing.T) {
	after := "2026-12-05T00:00:00Z"
	before := "2026-11-20T00:00:00Z"
	bot := map[string]any{"__typename": "Bot", "login": "ei-tfplan"}
	f := &fakeGitHub{
		notifications: []map[string]any{
			notification("1", "PullRequest", "assign", false, 1, "my pr"),
			notification("2", "PullRequest", "review_requested", true, 2, "approved then commented"),
			notification("3", "PullRequest", "review_requested", true, 3, "only bot and old comments"),
			notification("4", "CheckSuite", "ci_activity", true, 0, "Build and test workflow run failed for feat/x branch"),
			notification("5", "PullRequest", "review_requested", true, 404, "deleted"),
			notification("6", "Discussion", "mention", true, 7, "a discussion"),
			notification("7", "PullRequest", "review_requested", true, 8, "bot and team reviewers"),
		},
		pulls: map[string]any{
			"org/repo#1": pull("me", nil, nil),
			"org/repo#2": pull("alice", []map[string]any{{"state": "APPROVED", "author": actor("me")}}, []map[string]any{
				comment("IssueComment", actor("me"), after),
				comment("PullRequestReview", actor("alice"), after),
			}),
			"org/repo#8": func() map[string]any {
				p := pull("alice", nil, nil)
				p["reviewRequests"] = map[string]any{"nodes": []any{
					map[string]any{"requestedReviewer": map[string]any{"__typename": "Bot", "login": "copilot"}},
					map[string]any{"requestedReviewer": map[string]any{"__typename": "Team", "login": "infra"}},
					map[string]any{"requestedReviewer": actor("me")},
				}}
				return p
			}(),
			"org/repo#7": map[string]any{"url": "https://github.com/org/repo/discussions/7", "closed": true, "isAnswered": true, "author": actor("me"), "labels": map[string]any{"nodes": []any{}}},
			"org/repo#3": pull("bob", nil, []map[string]any{
				comment("IssueComment", bot, after),
				comment("IssueComment", actor("carol"), before),
			}),
		},
	}
	c, _, _ := newTestClient(t, &profile.Profile{IncludeRead: true, List: profile.Action{Max: 10, Conditions: []string{"*"}}}, f)
	c.fields = fieldSet{wholeEnv: true}
	got := collectFields(t, c)

	tests := []struct {
		id    string
		field string
		want  any
	}{
		{"1", "author_is_me", true},
		{"1", "reason", "assign"},
		{"1", "unread", false},
		{"1", "passed", true},
		{"2", "author_is_me", false},
		{"2", "my_review", "APPROVED"},
		{"2", "new_comments_by_others", true},
		{"2", "new_commenters", []string{"alice"}},
		{"3", "my_review", "COMMENTED"},
		{"3", "new_comments_by_others", false},
		{"3", "new_commenters", []string{"ei-tfplan[bot]"}},
		{"4", "is_check_suite", true},
		{"4", "workflow", "Build and test"},
		{"4", "conclusion", "failed"},
		{"4", "branch", "feat/x"},
		{"4", "html_url", "https://github.com/org/repo/actions?query=branch%3Afeat%2Fx"},
		{"6", "is_discussion", true},
		{"6", "answered", true},
		{"6", "author_is_me", true},
		{"6", "state", "closed"},
		{"7", "reviewers", []string{"copilot[bot]", "me"}},
		{"7", "review_teams", []string{"infra"}},
	}
	for _, tt := range tests {
		m, ok := got[tt.id]
		if !ok {
			t.Errorf("notification %s: missing", tt.id)
			continue
		}
		if fmt.Sprint(m[tt.field]) != fmt.Sprint(tt.want) {
			t.Errorf("notification %s: %s = %v, want %v", tt.id, tt.field, m[tt.field], tt.want)
		}
	}
	if _, ok := got["5"]; ok {
		t.Errorf("notification 5 (deleted pull request) should be skipped")
	}
	if f.graphqlCalls != 1 {
		t.Errorf("graphql calls = %d, want 1 batch", f.graphqlCalls)
	}
	if q := f.listQueries[0]; q.Get("all") != "true" || q.Get("is_done") != "false" {
		t.Errorf("include_read query = %v, want all=true&is_done=false", q)
	}
}

func TestUnreadOnlyByDefault(t *testing.T) {
	f := &fakeGitHub{notifications: []map[string]any{}}
	c, _, _ := newTestClient(t, &profile.Profile{List: profile.Action{Max: 10, Conditions: []string{"*"}}}, f)
	if err := c.Triage(context.Background()); err != nil {
		t.Fatal(err)
	}
	if q := f.listQueries[0]; q.Has("all") || q.Has("is_done") {
		t.Errorf("default query = %v, want neither all nor is_done", q)
	}
}

func TestActions(t *testing.T) {
	var ns []map[string]any
	pulls := map[string]any{}
	for i := 1; i <= 5; i++ {
		ns = append(ns, notification(fmt.Sprint(i), "PullRequest", "review_requested", true, i, fmt.Sprintf("pr %d", i)))
		pulls[fmt.Sprintf("org/repo#%d", i)] = pull("alice", nil, nil)
	}
	tests := []struct {
		name       string
		cfg        profile.Profile
		wantOpened int
		wantDone   []string
	}{
		{
			name:       "open without then_done leaves opened notifications",
			cfg:        profile.Profile{Open: profile.Action{Max: 2, Conditions: []string{"*"}}, Done: profile.Action{Max: 10, Conditions: []string{"*"}}},
			wantOpened: 2,
			wantDone:   []string{"3", "4", "5"},
		},
		{
			name:       "then_done marks only opened notifications as done",
			cfg:        profile.Profile{Open: profile.Action{Max: 2, Conditions: []string{"*"}, ThenDone: true}},
			wantOpened: 2,
			wantDone:   []string{"1", "2"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakeGitHub{notifications: ns, pulls: pulls}
			c, _, opened := newTestClient(t, &tt.cfg, f)
			if err := c.Triage(context.Background()); err != nil {
				t.Fatal(err)
			}
			if len(*opened) != tt.wantOpened {
				t.Errorf("opened %d, want %d", len(*opened), tt.wantOpened)
			}
			slices.Sort(f.done)
			if !slices.Equal(f.done, tt.wantDone) {
				t.Errorf("done = %v, want %v", f.done, tt.wantDone)
			}
			if f.userCalls != 1 {
				t.Errorf("/user called %d times, want 1", f.userCalls)
			}
		})
	}
}

func TestListOutput(t *testing.T) {
	f := &fakeGitHub{
		notifications: []map[string]any{notification("1", "CheckSuite", "ci_activity", true, 0, "CI workflow run failed for main branch")},
	}
	c, out, _ := newTestClient(t, &profile.Profile{List: profile.Action{Max: 10, Conditions: []string{"is_check_suite"}}}, f)
	if err := c.Triage(context.Background()); err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(out)
	if strings.Contains(string(b), "#-1") || !strings.Contains(string(b), "org/repo") {
		t.Errorf("unexpected list output: %q", b)
	}
}

func TestNewCommentsIgnoresOlderThanLastRead(t *testing.T) {
	lr, _ := time.Parse(time.RFC3339, lastRead)
	tl := []gqlTimelineItem{
		{Author: &gqlActor{Typename: "User", Login: "alice"}, CreatedAt: lr},
		{Author: &gqlActor{Typename: "User", Login: "me"}, CreatedAt: lr.Add(time.Hour)},
	}
	found, who := newComments(tl, lr, "me")
	if found || len(who) != 0 {
		t.Errorf("newComments = %v %v, want false []", found, who)
	}
}

func TestRateLimitStopsWithoutSplitting(t *testing.T) {
	var ns []map[string]any
	for i := 1; i <= 60; i++ {
		ns = append(ns, notification(fmt.Sprint(i), "PullRequest", "review_requested", true, i, "pr"))
	}
	f := &fakeGitHub{notifications: ns, graphqlStatus: http.StatusForbidden}
	c, _, _ := newTestClient(t, &profile.Profile{Done: profile.Action{Max: 100, Conditions: []string{"*"}}}, f)
	if err := c.Triage(context.Background()); err != nil {
		t.Fatal(err)
	}
	if f.graphqlCalls != 1 {
		t.Errorf("graphql calls = %d, want 1 (no retry, no split)", f.graphqlCalls)
	}
	if len(f.done) != 0 {
		t.Errorf("done = %v, want none: unfetched notifications must not be processed", f.done)
	}
}

func TestServerErrorSplitsBatch(t *testing.T) {
	ns := []map[string]any{
		notification("1", "PullRequest", "review_requested", true, 1, "pr"),
		notification("2", "PullRequest", "review_requested", true, 2, "pr"),
	}
	f := &fakeGitHub{notifications: ns, graphqlStatus: http.StatusBadGateway}
	c, _, _ := newTestClient(t, &profile.Profile{Done: profile.Action{Max: 100, Conditions: []string{"*"}}}, f)
	if err := c.Triage(context.Background()); err != nil {
		t.Fatal(err)
	}
	if f.graphqlCalls != 3 {
		t.Errorf("graphql calls = %d, want 3 (the batch, then each half)", f.graphqlCalls)
	}
	if len(f.done) != 0 {
		t.Errorf("done = %v, want none", f.done)
	}
}

func TestNewCommentsUsesSubmittedAtForReviews(t *testing.T) {
	lr, _ := time.Parse(time.RFC3339, lastRead)
	started := lr.Add(-time.Hour)
	submitted := lr.Add(time.Hour)
	tl := []gqlTimelineItem{
		{Author: &gqlActor{Typename: "User", Login: "alice"}, CreatedAt: started, SubmittedAt: &submitted},
	}
	found, who := newComments(tl, lr, "me")
	if !found || len(who) != 1 {
		t.Errorf("newComments = %v %v, want true [alice]", found, who)
	}
}

func TestSplittable(t *testing.T) {
	tests := []struct {
		err  error
		want bool
	}{
		{&queryError{message: "Something went wrong while executing your query. This may be the result of a timeout"}, true},
		{&queryError{message: "API rate limit exceeded", errType: "RATE_LIMITED"}, false},
		{&queryError{message: "Field 'foo' doesn't exist on type 'PullRequest'"}, false},
		{&github.ErrorResponse{Response: &http.Response{StatusCode: http.StatusBadGateway}}, true},
		{&github.ErrorResponse{Response: &http.Response{StatusCode: http.StatusForbidden}}, false},
		{&github.AbuseRateLimitError{}, false},
		{io.ErrUnexpectedEOF, true},
	}
	for _, tt := range tests {
		if got := splittable(tt.err); got != tt.want {
			t.Errorf("splittable(%v) = %v, want %v", tt.err, got, tt.want)
		}
	}
}

func TestReadSkipsAlreadyRead(t *testing.T) {
	ns := []map[string]any{
		notification("1", "PullRequest", "review_requested", false, 1, "already read"),
		notification("2", "PullRequest", "review_requested", true, 2, "unread"),
	}
	pulls := map[string]any{"org/repo#1": pull("alice", nil, nil), "org/repo#2": pull("alice", nil, nil)}
	f := &fakeGitHub{notifications: ns, pulls: pulls}
	c, _, _ := newTestClient(t, &profile.Profile{IncludeRead: true, Read: profile.Action{Max: 1, Conditions: []string{"*"}}}, f)
	if err := c.Triage(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(f.read, []string{"2"}) {
		t.Errorf("read = %v, want [2]: an already read notification must not use up max", f.read)
	}
}

func TestStopsFetchingWhenActionsAreUsedUp(t *testing.T) {
	var ns []map[string]any
	pulls := map[string]any{}
	for i := 1; i <= 60; i++ {
		ns = append(ns, notification(fmt.Sprint(i), "PullRequest", "review_requested", true, i, "pr"))
		pulls[fmt.Sprintf("org/repo#%d", i)] = pull("alice", nil, nil)
	}
	f := &fakeGitHub{notifications: ns, pulls: pulls}
	c, _, opened := newTestClient(t, &profile.Profile{Open: profile.Action{Max: 2, Conditions: []string{"*"}, ThenDone: true}}, f)
	if err := c.Triage(context.Background()); err != nil {
		t.Fatal(err)
	}
	if f.graphqlCalls != 1 {
		t.Errorf("graphql calls = %d, want 1: the rest is not needed once open reached max", f.graphqlCalls)
	}
	if len(*opened) != 2 || len(f.done) != 2 {
		t.Errorf("opened %d, done %d, want 2 and 2", len(*opened), len(f.done))
	}
}

func TestWindowsCountOnlyQueriedItems(t *testing.T) {
	var items []*item
	for range 60 {
		items = append(items, &item{subjectType: "PullRequest"}, &item{subjectType: "CheckSuite"})
	}
	var sizes []int
	for w := range windows(items) {
		sizes = append(sizes, len(slices.DeleteFunc(slices.Clone(w), func(it *item) bool { return !fetchedByGraphQL(it) })))
	}
	if !slices.Equal(sizes, []int{25, 25, 10}) {
		t.Errorf("queried items per window = %v, want [25 25 10]", sizes)
	}
}

func TestNewCommentsIgnoresBareApprovals(t *testing.T) {
	lr, _ := time.Parse(time.RFC3339, lastRead)
	at := lr.Add(time.Hour)
	alice := &gqlActor{Typename: "User", Login: "alice"}
	review := func(state, body string, inline int) gqlTimelineItem {
		it := gqlTimelineItem{Author: alice, CreatedAt: at, SubmittedAt: &at, State: state, Body: body}
		it.Comments.TotalCount = inline
		return it
	}
	tests := []struct {
		name string
		item gqlTimelineItem
		want bool
	}{
		{"bare approval", review("APPROVED", " ", 0), false},
		{"approval with text", review("APPROVED", "LGTM, one nit", 0), true},
		{"approval with inline comments", review("APPROVED", "", 1), true},
		{"comment-only review", review("COMMENTED", "", 1), true},
		{"changes requested", review("CHANGES_REQUESTED", "", 0), true},
	}
	for _, tt := range tests {
		found, who := newComments([]gqlTimelineItem{tt.item}, lr, "me")
		if found != tt.want || len(who) != 1 {
			t.Errorf("%s: newComments = %v %v, want %v [alice]", tt.name, found, who, tt.want)
		}
	}
}

func TestListsEveryPageInOrder(t *testing.T) {
	var ns []map[string]any
	var want []string
	for i := 1; i <= 230; i++ {
		ns = append(ns, notification(fmt.Sprint(i), "CheckSuite", "ci_activity", true, 0, "CI workflow run failed for main branch"))
		want = append(want, fmt.Sprint(i))
	}
	for _, noLastPage := range []bool{false, true} {
		f := &fakeGitHub{notifications: ns, noLastPage: noLastPage}
		c, _, _ := newTestClient(t, &profile.Profile{}, f)
		all, err := c.listNotifications(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, n := range all {
			got = append(got, n.GetID())
		}
		if !slices.Equal(got, want) {
			t.Errorf("noLastPage=%v: got %d notifications %v, want 1..230 in order", noLastPage, len(got), got)
		}
		if len(f.listQueries) != 5 {
			t.Errorf("noLastPage=%v: %d list calls, want 5", noLastPage, len(f.listQueries))
		}
	}
}

func TestFetchesOnlyUsedFields(t *testing.T) {
	optional := []string{"labels(", "assignees(", "mergeable", "mergeStateStatus", "reviewDecision", "reviewRequests(", "reviews(", "latestOpinionatedReviews(", "viewerLatestReview", "statusCheckRollup", "timelineItems("}
	action := func(conds ...string) profile.Action { return profile.Action{Max: 10, Conditions: conds} }
	tests := []struct {
		name string
		cfg  profile.Profile
		want []string
	}{
		{"always fetched fields only", profile.Profile{Done: action("closed || merged || author_is_me")}, nil},
		{"list shows the check status", profile.Profile{List: action("*")}, []string{"statusCheckRollup"}},
		{"my_review", profile.Profile{Done: action("closed && my_review == ''")}, []string{"latestOpinionatedReviews(", "viewerLatestReview"}},
		{"name inside a builtin", profile.Profile{Open: action("any(labels, # == 'x') && me in reviewers")}, []string{"labels(", "reviewRequests("}},
		{"new comments", profile.Profile{Read: action("!new_comments_by_others")}, []string{"timelineItems("}},
		{"action without max", profile.Profile{Done: action("closed"), Open: profile.Action{Conditions: []string{"mergeable"}}}, nil},
		{"invalid condition", profile.Profile{Done: action("closed &&")}, optional},
		{"whole environment", profile.Profile{Done: action("$env['mergeable']")}, optional},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakeGitHub{
				notifications: []map[string]any{notification("1", "PullRequest", "review_requested", true, 1, "pr")},
				pulls:         map[string]any{"org/repo#1": pull("alice", nil, nil)},
			}
			c, _, _ := newTestClient(t, &tt.cfg, f)
			collectFields(t, c)
			for _, field := range optional {
				if got, want := strings.Contains(f.graphqlQuery, field), slices.Contains(tt.want, field); got != want {
					t.Errorf("query has %s = %v, want %v", field, got, want)
				}
			}
		})
	}
}

// TestSelectionsMatchAppliedFields guards against filling in a condition field
// from the response, for a type of notification, without fetching it.
func TestSelectionsMatchAppliedFields(t *testing.T) {
	tests := []struct {
		subjectType string
		selections  []selection
	}{
		{"PullRequest", pullRequestSelections},
		{"Issue", issueSelections},
		{"Discussion", discussionSelections},
	}
	for _, tt := range tests {
		t.Run(tt.subjectType, func(t *testing.T) {
			f := &fakeGitHub{pulls: map[string]any{"org/repo#1": pull("alice", nil, nil)}}
			c, _, _ := newTestClient(t, &profile.Profile{}, f)
			it := &item{n: &github.Notification{}, m: map[string]any{}, subjectType: tt.subjectType, owner: "org", repo: "repo", number: 1}
			if err := c.enrichBatch(context.Background(), []*item{it}); err != nil {
				t.Fatal(err)
			}
			var applied, selected []string
			for name := range it.m {
				applied = append(applied, name)
			}
			for _, sel := range tt.selections {
				selected = append(selected, sel.fields...)
			}
			slices.Sort(applied)
			slices.Sort(selected)
			if !slices.Equal(applied, selected) {
				t.Errorf("applied fields = %v\nselected fields = %v", applied, selected)
			}
		})
	}
}

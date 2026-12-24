package gh

import (
	"slices"
	"strings"

	"github.com/expr-lang/expr/ast"
	"github.com/expr-lang/expr/parser"
	"github.com/k1LoW/gh-triage/profile"
)

// fieldSet holds the condition fields a profile uses. GitHub spends most of a
// query on a few of them, such as mergeable, so only the used ones are fetched.
type fieldSet struct {
	all  bool
	used map[string]bool
}

func (s fieldSet) any(names ...string) bool {
	return s.all || slices.ContainsFunc(names, func(name string) bool { return s.used[name] })
}

// identifiers collects the names an expression refers to.
type identifiers map[string]bool

func (ids identifiers) Visit(node *ast.Node) {
	if id, ok := (*node).(*ast.IdentifierNode); ok {
		ids[id.Value] = true
	}
}

// usedFields returns the fields used by the actions that can run. It falls back
// to every field when a condition cannot be parsed or reads the whole
// environment through $env.
func usedFields(cfg *profile.Profile) fieldSet {
	ids := identifiers{}
	for _, a := range []profile.Action{cfg.Open, cfg.Done, cfg.Unsubscribe, cfg.Read, cfg.List} {
		if a.Max <= 0 {
			continue
		}
		for _, cond := range a.Conditions {
			if cond == "*" {
				continue
			}
			tree, err := parser.Parse(cond)
			if err != nil {
				return fieldSet{all: true}
			}
			ast.Walk(&tree.Node, ids)
		}
	}
	if ids["$env"] {
		return fieldSet{all: true}
	}
	if cfg.List.Max > 0 && len(cfg.List.Conditions) > 0 {
		ids["passed"] = true // printItem shows the check status
	}
	return fieldSet{used: ids}
}

// selection is a part of a GraphQL query and the condition fields it fills in.
type selection struct {
	query  string
	fields []string
}

func (s fieldSet) selectFields(selections []selection) string {
	var qs []string
	for _, sel := range selections {
		if len(sel.fields) == 0 || s.any(sel.fields...) {
			qs = append(qs, sel.query)
		}
	}
	return strings.Join(qs, " ")
}

const actorFields = `__typename login`

// commonSelections are the fields of pull requests, issues and discussions.
// The first one has no condition fields: it is cheap and always fetched.
var commonSelections = []selection{
	{query: `url closed author{` + actorFields + `}`},
	{query: `labels(first:50){nodes{name}}`, fields: []string{"labels"}},
}

var assigneesSelection = selection{query: `assignees(first:20){nodes{login}}`, fields: []string{"assignees"}}

var issueSelections = slices.Concat(commonSelections, []selection{
	assigneesSelection,
	timelineSelection(false),
})

var pullRequestSelections = slices.Concat(commonSelections, []selection{
	assigneesSelection,
	{query: `isDraft merged`},
	{query: `mergeable`, fields: []string{"mergeable"}},
	{query: `mergeStateStatus`, fields: []string{"mergeable_state"}},
	{query: `reviewDecision`, fields: []string{"review_decision"}},
	// A team has no login, so its name is read into the same field.
	{query: `reviewRequests(first:30){nodes{requestedReviewer{__typename ... on User{login} ... on Bot{login} ... on Mannequin{login} ... on Team{login:name}}}}`, fields: []string{"reviewers", "review_teams"}},
	{query: `reviews(first:50){nodes{state}}`, fields: []string{"approved", "review_states"}},
	{query: `latestOpinionatedReviews(first:50){nodes{state author{` + actorFields + `}}} viewerLatestReview{state}`, fields: []string{"my_review"}},
	{query: `commits(last:1){nodes{commit{statusCheckRollup{state}}}}`, fields: []string{"passed", "failed", "in_progress", "status_passed", "checks_passed"}},
	timelineSelection(true),
})

var discussionSelections = slices.Concat(commonSelections, []selection{
	{query: `isAnswered`},
})
